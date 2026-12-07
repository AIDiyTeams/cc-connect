package codex

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// Hosted renders reuse the platform's licensed crawler through Portal
// ExternalData, exactly as the tomako_external_data tool does: Portal checks the
// provider contract, reserves and settles the task budget, and writes the usage
// ledger. The bridge holds no crawler credentials and adds no provider client.
const (
	webHostedOperation   = "post_firecrawl_scrape"
	webHostedMaxPriceUSD = 0.02
	webHostedMaxChars    = 400000
	webHostedReadLimit   = 100 // Portal pages text in fixed 12000-character parts; limit must be 1..100
	webHostedContractTTL = 10 * time.Minute
)

// webHostedPage is the input web-read.mjs --hosted-stdin turns into a page.
// A homepage crawl for brand analysis asks for the page's HTML instead.
type webHostedPage struct {
	FinalURL    string `json:"finalUrl"`
	HTTPStatus  int    `json:"httpStatus"`
	Title       string `json:"title"`
	Description string `json:"description"`
	Markdown    string `json:"markdown,omitempty"`
	HTML        string `json:"-"`
}

// The page content a hosted crawl returns: readable text for reading a page,
// the page's own HTML where the brand collector extracts identity from markup.
type webHostedFormat string

const (
	webHostedMarkdownFormat webHostedFormat = "markdown"
	webHostedHTMLFormat     webHostedFormat = "rawHtml"
)

var webHostedContracts = struct {
	sync.Mutex
	revision map[string]string
	at       map[string]time.Time
}{revision: map[string]string{}, at: map[string]time.Time{}}

func (s *appServerSession) hostedRenderCredentials() (string, string, core.SessionRuntime, bool) {
	s.runtimeMu.RLock()
	runtime := s.runtime
	s.runtimeMu.RUnlock()
	if runtime.ToolProfile == core.ToolProfilePublicResearch && !runtime.ResearchExternalData {
		return "", "", runtime, false
	}
	token := strings.TrimSpace(runtime.MachineCapabilityToken)
	if token == "" {
		token = strings.TrimSpace(runtime.ImageCapabilityToken)
	}
	origin := strings.TrimRight(envValue(core.MergeEnv(os.Environ(), s.extraEnv), "SKILL_RESULT_API_URL"), "/")
	if origin == "" {
		origin = "https://tomako.ai"
	}
	ok := token != "" && externalDataTrustedOrigins[origin] &&
		taskRuntimeIDPattern.MatchString(runtime.WorkspaceID) && taskRuntimeIDPattern.MatchString(runtime.BrandID)
	return origin, token, runtime, ok
}

func (s *appServerSession) hostedRenderAvailable() bool {
	_, _, _, ok := s.hostedRenderCredentials()
	return ok
}

func webHostedArguments(address string, format webHostedFormat) map[string]any {
	return map[string]any{"body": map[string]any{
		"url": address, "formats": []any{string(format)}, "onlyCleanContent": false, "proxy": "basic",
	}}
}

// renderHosted renders one public https page with the hosted crawler.
func (s *appServerSession) renderHosted(address string) (webHostedPage, error) {
	return s.crawlHosted(address, webHostedMarkdownFormat)
}

// crawlHosted crawls one public https page with the hosted crawler and
// returns the requested content.
func (s *appServerSession) crawlHosted(address string, format webHostedFormat) (webHostedPage, error) {
	parsed, err := url.Parse(address)
	if err != nil || parsed.Scheme != "https" || strings.HasSuffix(strings.ToLower(parsed.Path), ".pdf") {
		return webHostedPage{}, errors.New("the hosted crawler reads https HTML pages only")
	}
	origin, token, runtime, ok := s.hostedRenderCredentials()
	if !ok {
		return webHostedPage{}, errors.New("no hosted crawler for this task")
	}
	ctx := s.ctx
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, webHostedRenderBudget)
	defer cancel()
	call := func(arguments map[string]any) (json.RawMessage, error) {
		request, err := buildExternalDataRequest(origin, runtime, arguments)
		if err != nil {
			return nil, err
		}
		return doExternalDataRequest(ctx, request, token, runtime)
	}

	began := time.Now()
	var receipt struct {
		ResultID      string          `json:"resultId"`
		Status        string          `json:"status"`
		ActualCostUSD json.Number     `json:"actualCostUsd"`
		ProviderError json.RawMessage `json:"providerError"`
	}
	for attempt := 0; attempt < 2; attempt++ {
		revision, err := webHostedContract(origin, address, attempt > 0, call)
		if err != nil {
			return webHostedPage{}, err
		}
		sum := sha256.Sum256([]byte(strings.Join([]string{runtime.WorkspaceID, runtime.BrandID, runtime.TaskID, address, revision,
			fmt.Sprint(time.Now().Unix() / int64(webHostedContractTTL/time.Second))}, "\n")))
		prefix := "tomako-web-read-"
		if format == webHostedHTMLFormat {
			prefix = "tomako-brand-home-"
		}
		data, err := call(map[string]any{"action": "execute", "operationId": webHostedOperation,
			"requestId": prefix + hex.EncodeToString(sum[:])[:40], "contractRevision": revision,
			"arguments": webHostedArguments(address, format), "maxPriceUsd": webHostedMaxPriceUSD})
		if err != nil {
			if attempt == 0 && strings.Contains(err.Error(), "HTTP 400") {
				continue // usually a changed contract revision; describe again once
			}
			return webHostedPage{}, err
		}
		decoder := json.NewDecoder(strings.NewReader(string(data)))
		decoder.UseNumber()
		if err := decoder.Decode(&receipt); err != nil {
			return webHostedPage{}, fmt.Errorf("hosted crawler receipt unreadable: %w", err)
		}
		break
	}
	if receipt.Status != "SUCCEEDED" || !externalDataResultID.MatchString(receipt.ResultID) {
		return webHostedPage{}, fmt.Errorf("hosted crawler status %q %s", receipt.Status, limitRunes(string(receipt.ProviderError), 200))
	}

	page := webHostedPage{FinalURL: address, HTTPStatus: 200}
	content, err := webHostedContent(receipt.ResultID, string(format), call)
	if err != nil {
		return webHostedPage{}, err
	}
	if format == webHostedHTMLFormat {
		page.HTML = content
	} else {
		page.Markdown = content
	}
	if data, err := call(map[string]any{"action": "read", "resultId": receipt.ResultID, "pointer": "/data/data/metadata"}); err == nil {
		var envelope struct {
			Data struct {
				StatusCode  json.Number `json:"statusCode"`
				Title       any         `json:"title"`
				Description any         `json:"description"`
				URL         string      `json:"url"`
				SourceURL   string      `json:"sourceURL"`
			} `json:"data"`
		}
		decoder := json.NewDecoder(strings.NewReader(string(data)))
		decoder.UseNumber()
		if decoder.Decode(&envelope) == nil {
			meta := envelope.Data
			if code, err := meta.StatusCode.Int64(); err == nil && code > 0 {
				page.HTTPStatus = int(code)
			}
			page.Title, page.Description = webHostedText(meta.Title), webHostedText(meta.Description)
			if final, err := url.Parse(meta.URL); err == nil && final.Scheme == "https" && isPublicHostname(final.Hostname()) {
				page.FinalURL = final.String()
			}
		}
	}
	slog.Info("codex web reader: hosted render", "host", parsed.Hostname(), "operation", webHostedOperation,
		"costUsd", receipt.ActualCostUSD.String(), "elapsedMs", time.Since(began).Milliseconds(),
		"format", string(format), "chars", len(content), "resultId", receipt.ResultID, "task", runtime.TaskID)
	return page, nil
}

// webHostedContract returns the operation's current contract revision, cached
// per Portal origin; refresh describes it again.
func webHostedContract(origin, address string, refresh bool, call func(map[string]any) (json.RawMessage, error)) (string, error) {
	webHostedContracts.Lock()
	revision, at := webHostedContracts.revision[origin], webHostedContracts.at[origin]
	webHostedContracts.Unlock()
	if !refresh && revision != "" && time.Since(at) < webHostedContractTTL {
		return revision, nil
	}
	data, err := call(map[string]any{"action": "describe", "operationId": webHostedOperation, "view": "compact",
		"arguments": webHostedArguments(address, webHostedMarkdownFormat)})
	if err != nil {
		return "", err
	}
	var contract struct {
		ContractRevision   string `json:"contractRevision"`
		ExecutionSupported *bool  `json:"execution_supported"`
	}
	if json.Unmarshal(data, &contract) != nil || contract.ContractRevision == "" ||
		(contract.ExecutionSupported != nil && !*contract.ExecutionSupported) {
		return "", errors.New("hosted crawler contract unavailable")
	}
	webHostedContracts.Lock()
	webHostedContracts.revision[origin], webHostedContracts.at[origin] = contract.ContractRevision, time.Now()
	webHostedContracts.Unlock()
	return contract.ContractRevision, nil
}

func webHostedContent(resultID, field string, call func(map[string]any) (json.RawMessage, error)) (string, error) {
	var text strings.Builder
	for _, pointer := range []string{"/data/data/" + field, "/data/" + field} {
		offset := 0
		for text.Len() < webHostedMaxChars {
			data, err := call(map[string]any{"action": "read", "resultId": resultID, "pointer": pointer,
				"offset": float64(offset), "limit": float64(webHostedReadLimit)})
			if err != nil {
				break
			}
			var part struct {
				Data       *string `json:"data"`
				NextOffset *int    `json:"nextOffset"`
				HasMore    bool    `json:"hasMore"`
			}
			if json.Unmarshal(data, &part) != nil || part.Data == nil {
				break
			}
			text.WriteString(*part.Data)
			if !part.HasMore || part.NextOffset == nil || *part.NextOffset <= offset {
				return text.String(), nil
			}
			offset = *part.NextOffset
		}
		if text.Len() > 0 {
			return text.String(), nil
		}
	}
	return "", errors.New("hosted crawler returned no page text")
}

func webHostedText(value any) string {
	switch typed := value.(type) {
	case string:
		return typed
	case []any:
		if len(typed) > 0 {
			if first, ok := typed[0].(string); ok {
				return first
			}
		}
	}
	return ""
}
