package codex

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A collector that refuses under --defer-refused-homepage and, with
// --hosted-homepage-stdin, reports what it was handed.
const refusingBrandCrawler = `
const args = process.argv.slice(2);
if (args.includes('--defer-refused-homepage')) { process.stderr.write('homepage_refused:abnormal_http_status\n'); process.exit(10); }
if (!args.includes('--hosted-homepage-stdin')) { console.log(JSON.stringify({type:'platform_result', result:{source:'direct', args}})); process.exit(0); }
let input = ''; process.stdin.on('data', c => input += c); process.stdin.on('end', () => {
  const page = JSON.parse(input);
  console.log(JSON.stringify({type:'platform_result', result:{source:'hosted', status: page.httpStatus, title: page.title, markdown: page.markdown, args}}));
});`

func brandCrawlTestSession(t *testing.T, crawler string) *appServerSession {
	t.Helper()
	s := webReadTestSession(t, "")
	script := filepath.Join(s.workDir, "brand-crawl.mjs")
	if err := os.WriteFile(script, []byte(crawler), 0600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("TOMAKO_BRAND_CRAWL_SCRIPT", script)
	s.runtime.Scene = "brand_analysis"
	return s
}

func TestBrandEvidenceRefusedHomepageIsReadByTheHostedCrawler(t *testing.T) {
	s := brandCrawlTestSession(t, refusingBrandCrawler)
	captured := hostedCrawlerPortal(t, s, "# BagClaim\n\nClaim pack.")
	result, err := s.collectBrandEvidence(map[string]any{"url": "https://example.com"})
	if err != nil {
		t.Fatal(err)
	}
	if result["source"] != "hosted" || result["markdown"] != "# BagClaim\n\nClaim pack." || result["title"] != "Pricing" {
		t.Fatalf("hosted homepage not handed to the collector: %v", result)
	}
	args, _ := json.Marshal(result["args"])
	if strings.Contains(string(args), "--defer-refused-homepage") {
		t.Fatalf("second run deferred again: %s", args)
	}
	var execute map[string]any
	for _, call := range *captured {
		if strings.HasSuffix(call.path, "/execute") {
			_ = json.Unmarshal(call.body, &execute)
		}
	}
	// The crawler's contract allows Markdown only; the collector rebuilds the page from it.
	body := execute["arguments"].(map[string]any)["body"].(map[string]any)
	if formats, _ := json.Marshal(body["formats"]); string(formats) != `["markdown"]` {
		t.Fatalf("execute=%v", execute)
	}
}

func TestBrandEvidenceSaysTheSiteRefusedWhenTheHostedCrawlerFails(t *testing.T) {
	s := brandCrawlTestSession(t, refusingBrandCrawler)
	s.runtime.MachineCapabilityToken = "machine-capability-secret"
	externalDataTestServer(t, s, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadGateway) })
	_, err := s.collectBrandEvidence(map[string]any{"url": "https://example.com"})
	if err == nil || !strings.Contains(err.Error(), "refused automated reading") {
		t.Fatalf("err=%v", err)
	}
}

func TestBrandEvidenceWithoutAHostedCrawlerKeepsTheLocalBrowser(t *testing.T) {
	s := brandCrawlTestSession(t, refusingBrandCrawler)
	result, err := s.collectBrandEvidence(map[string]any{"url": "https://example.com"})
	if err != nil || result["source"] != "direct" {
		t.Fatalf("result=%v err=%v", result, err)
	}
	if args, _ := json.Marshal(result["args"]); strings.Contains(string(args), "--defer-refused-homepage") {
		t.Fatalf("deferred without a hosted crawler: %s", args)
	}
}
