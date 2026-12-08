package codex

import (
	"encoding/json"
	"io"
	"net/http"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// isolateBrowserSlots gives one test its own host-wide slot directory and waits.
func isolateBrowserSlots(t *testing.T, slots int) string {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node is not installed")
	}
	dir := t.TempDir()
	previous := []any{webBrowserLockDir, webBrowserSlotCount, webBrowserWaitHosted, webBrowserWaitLocally, webReadMemAvailableMB}
	webBrowserLockDir, webBrowserSlotCount = dir, slots
	webBrowserWaitHosted, webBrowserWaitLocally = 50*time.Millisecond, 300*time.Millisecond
	webReadMemAvailableMB = func() (int, bool) { return 0, false }
	t.Cleanup(func() {
		webBrowserLockDir, webBrowserSlotCount = previous[0].(string), previous[1].(int)
		webBrowserWaitHosted, webBrowserWaitLocally = previous[2].(time.Duration), previous[3].(time.Duration)
		webReadMemAvailableMB = previous[4].(func() (int, bool))
	})
	return dir
}

func holdAllBrowserSlots(t *testing.T, dir string, slots int) {
	t.Helper()
	for i := 0; i < slots; i++ {
		release, ok := tryBrowserSlot(dir, slots)
		if !ok {
			t.Fatalf("slot %d unavailable", i)
		}
		t.Cleanup(release)
	}
}

// A stub reader that needs a render unless it is granted one, and reports how it ran.
const renderNeedingReader = `const a = process.argv.slice(2);
if (a.includes('--defer-render')) { process.stdout.write(JSON.stringify({renderNeeded: true, reason: 'incomplete'})); process.exit(10); }
if (a.includes('--hosted-stdin')) { let s=''; for await (const c of process.stdin) s+=c; const page = JSON.parse(s); process.stdout.write('[Web page text]\nhosted ' + page.finalUrl + ' ' + page.httpStatus + ' ' + page.markdown); process.exit(0); }
process.stdout.write((a.includes('--render=never') ? '[Web page text]\ndirect ' : '[Web page text]\nrendered ') + a.slice(1).join(' '));`

func TestWebReadDirectReadsDoNotQueueBehindBrowserSlots(t *testing.T) {
	dir := isolateBrowserSlots(t, 2)
	holdAllBrowserSlots(t, dir, 2)
	// Each stub reader waits until four readers run at once; the old two-slot pool never got there.
	s := webReadTestSession(t, `import fs from 'node:fs';
const dir = process.env.HOME + '/running'; fs.mkdirSync(dir, {recursive: true}); fs.writeFileSync(dir + '/' + process.pid, '');
const until = Date.now() + 10000;
const poll = () => fs.readdirSync(dir).length >= 4 ? process.stdout.write('[Web page text]\nconcurrent')
  : Date.now() > until ? process.stdout.write('[Web page text]\nalone') : setTimeout(poll, 20);
poll();`)
	t.Setenv("HOME", s.workDir)
	var wg sync.WaitGroup
	outs := make(chan string, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			out, err := s.readWebPage(map[string]any{"url": "https://example.com/p" + string(rune('a'+i))})
			if err != nil {
				t.Errorf("direct read failed while browsers were busy: %v", err)
			}
			outs <- out
		}(i)
	}
	wg.Wait()
	close(outs)
	for out := range outs {
		if !strings.HasSuffix(out, "concurrent") {
			t.Fatalf("direct reads were serialized: %q", out)
		}
	}
	if len(webFetchSlots) != 0 {
		t.Fatal("direct-read pool leaked")
	}
}

func TestWebReadBrowserSlotsAreHostWideFileLocks(t *testing.T) {
	dir := isolateBrowserSlots(t, 2)
	first, ok1 := tryBrowserSlot(dir, 2)
	second, ok2 := tryBrowserSlot(dir, 2)
	if !ok1 || !ok2 {
		t.Fatal("two slots should be free")
	}
	if _, ok := tryBrowserSlot(dir, 2); ok {
		t.Fatal("a third browser exceeded the host-wide limit")
	}
	// Another bridge process sees the same files.
	if entries, _ := filepath.Glob(filepath.Join(dir, "slot-*.lock")); len(entries) != 2 {
		t.Fatalf("lock files=%v", entries)
	}
	first()
	third, ok := tryBrowserSlot(dir, 2)
	if !ok {
		t.Fatal("a released slot was not reusable")
	}
	third()
	second()
	webReadMemAvailableMB = func() (int, bool) { return webBrowserMinFreeMB - 1, true }
	if release, ok := acquireBrowserSlot(t.Context(), 0); ok {
		release()
		t.Fatal("a browser started while the host was short of memory")
	}
}

func TestWebReadRenderTakesABrowserSlotAndReusesTheFetch(t *testing.T) {
	isolateBrowserSlots(t, 1)
	s := webReadTestSession(t, renderNeedingReader)
	out, err := s.readWebPage(map[string]any{"url": "https://example.com/app"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "rendered") || !strings.Contains(out, "--render=auto --prefetched") {
		t.Fatalf("render did not reuse the deferred fetch: %q", out)
	}
	if release, ok := tryBrowserSlot(webBrowserLockDir, 1); !ok {
		t.Fatal("the render kept its browser slot")
	} else {
		release()
	}
}

func TestWebReadNeverReportsBusyWhenNoRenderIsAvailable(t *testing.T) {
	dir := isolateBrowserSlots(t, 1)
	holdAllBrowserSlots(t, dir, 1)
	s := webReadTestSession(t, renderNeedingReader)
	out, err := s.readWebPage(map[string]any{"url": "https://example.com/app"})
	if err != nil {
		t.Fatalf("a full browser pool became an error: %v", err)
	}
	if !strings.Contains(out, "No browser render was available") || !strings.Contains(out, "direct") || !strings.Contains(out, "--render=never --prefetched") {
		t.Fatalf("fallback was not the directly fetched text: %q", out)
	}
}

func TestWebReadSameAddressIsFetchedOnceForConcurrentReaders(t *testing.T) {
	isolateBrowserSlots(t, 2)
	s := webReadTestSession(t, `import fs from 'node:fs';
const f = process.env.HOME + '/page-cache';
if (fs.existsSync(f)) { process.stdout.write('[Web page text]\nhit'); process.exit(0); }
setTimeout(() => { fs.writeFileSync(f, 'x'); process.stdout.write('[Web page text]\nmiss'); }, 300);`)
	t.Setenv("HOME", s.workDir)
	results := make(chan string, 3)
	var wg sync.WaitGroup
	for i := 0; i < 3; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, err := s.readWebPage(map[string]any{"url": "https://example.com/pricing#plans"})
			if err != nil {
				t.Error(err)
			}
			results <- out
		}()
	}
	wg.Wait()
	close(results)
	misses := 0
	for out := range results {
		if strings.HasSuffix(out, "miss") {
			misses++
		}
	}
	if misses != 1 {
		t.Fatalf("concurrent reads of one address fetched %d times", misses)
	}
}

func hostedCrawlerPortal(t *testing.T, s *appServerSession, markdown string) *[]externalDataCapture {
	t.Helper()
	s.runtime.MachineCapabilityToken = "machine-capability-secret"
	captured := externalDataTestServer(t, s, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/describe"):
			_, _ = io.WriteString(w, `{"code":0,"data":{"operation_id":"post_firecrawl_scrape","contractRevision":"rev-9","execution_supported":true}}`)
		case strings.HasSuffix(r.URL.Path, "/execute"):
			_, _ = io.WriteString(w, `{"code":0,"data":{"resultId":"`+testResultID+`","status":"SUCCEEDED","actualCostUsd":0.001071}}`)
		case strings.Contains(r.URL.RawQuery, "metadata"):
			_, _ = io.WriteString(w, `{"code":0,"data":{"data":{"statusCode":200,"title":"Pricing","url":"https://example.com/pricing"}}}`)
		default:
			// Portal's text pages: offset in characters, 1 <= limit <= 100, fixed-size parts.
			offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
			if limit, _ := strconv.Atoi(r.URL.Query().Get("limit")); limit < 1 || limit > 100 {
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"code":400,"msg":"分页无效"}`)
				return
			}
			end := min(offset+10, len(markdown))
			var next any
			if end < len(markdown) {
				next = end
			}
			body, _ := json.Marshal(map[string]any{"code": 0, "data": map[string]any{"data": markdown[offset:end], "totalChars": len(markdown), "nextOffset": next, "hasMore": next != nil}})
			_, _ = w.Write(body)
		}
	})
	webHostedContracts.Lock()
	webHostedContracts.revision = map[string]string{}
	webHostedContracts.Unlock()
	return captured
}

func TestWebReadOverflowsToTheHostedCrawlerWhenBrowsersAreBusy(t *testing.T) {
	dir := isolateBrowserSlots(t, 2)
	holdAllBrowserSlots(t, dir, 2)
	s := webReadTestSession(t, renderNeedingReader)
	captured := hostedCrawlerPortal(t, s, "# Pricing\n\nTeam costs $29.")
	out, err := s.readWebPage(map[string]any{"url": "https://example.com/pricing"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "hosted https://example.com/pricing 200 # Pricing") {
		t.Fatalf("hosted page not handed to the reader: %q", out)
	}
	var execute map[string]any
	for _, call := range *captured {
		if call.capability != "machine-capability-secret" {
			t.Fatal("Portal call without the task capability")
		}
		if strings.HasSuffix(call.path, "/execute") {
			_ = json.Unmarshal(call.body, &execute)
		}
	}
	// Billing goes through Portal ExternalData with a bounded cost reservation.
	if execute["operationId"] != webHostedOperation || execute["maxPriceUsd"] != webHostedMaxPriceUSD ||
		execute["contractRevision"] != "rev-9" || !strings.HasPrefix(execute["requestId"].(string), "tomako-web-read-") {
		t.Fatalf("execute=%v", execute)
	}
}

func TestWebReadRefusedPageGoesToTheHostedCrawlerBeforeALocalBrowser(t *testing.T) {
	isolateBrowserSlots(t, 2)
	s := webReadTestSession(t, strings.Replace(renderNeedingReader, "'incomplete'", "'refused'", 1))
	hostedCrawlerPortal(t, s, "Readable through the crawler.")
	out, err := s.readWebPage(map[string]any{"url": "https://example.com/blocked"})
	if err != nil || !strings.Contains(out, "hosted") || strings.Contains(out, "rendered") {
		t.Fatalf("refused page: %q %v", out, err)
	}
}

func TestWebReadHostedCrawlerFailureFallsBackToALocalBrowser(t *testing.T) {
	isolateBrowserSlots(t, 1)
	s := webReadTestSession(t, strings.Replace(renderNeedingReader, "'incomplete'", "'refused'", 1))
	s.runtime.MachineCapabilityToken = "machine-capability-secret"
	externalDataTestServer(t, s, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadGateway)
	})
	out, err := s.readWebPage(map[string]any{"url": "https://example.com/blocked"})
	if err != nil || !strings.Contains(out, "rendered") {
		t.Fatalf("no local render after the crawler failed: %q %v", out, err)
	}
}

func TestResearchSearchOriginalPagesUseTheDirectReadPool(t *testing.T) {
	dir := isolateBrowserSlots(t, 1)
	holdAllBrowserSlots(t, dir, 1)
	for i := 0; i < cap(webInventorySlots); i++ {
		release, err := acquireWebInventorySlot(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(release)
	}
	s := webReadTestSession(t, "process.stdout.write(process.argv.slice(2).join(' '))")
	out := s.readSearchResults([]webSearchItem{{URL: "https://example.com/a"}}, 1)
	if !strings.HasSuffix(out, "--render=never --max-chars=3000 https://example.com/a") {
		t.Fatalf("readTop waited on inventory or browser budgets: %q", out)
	}
}

func TestWebReadRefusedPageDoesNotQueueForABrowserAfterTheCrawlerFails(t *testing.T) {
	dir := isolateBrowserSlots(t, 1)
	holdAllBrowserSlots(t, dir, 1)
	webBrowserWaitLocally = 30 * time.Second
	s := webReadTestSession(t, strings.Replace(renderNeedingReader, "'incomplete'", "'refused'", 1))
	s.runtime.MachineCapabilityToken = "machine-capability-secret"
	externalDataTestServer(t, s, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadGateway) })
	began := time.Now()
	out, err := s.readWebPage(map[string]any{"url": "https://example.com/blocked"})
	if err != nil || !strings.Contains(out, "No browser render was available") {
		t.Fatalf("refused page: %q %v", out, err)
	}
	if elapsed := time.Since(began); elapsed > 10*time.Second {
		t.Fatalf("waited %s for a local browser after the crawler failed", elapsed)
	}
}

// A crawler that refuses the site itself (Reddit, for one) is told to the Agent
// once, and later reads of that site do not buy the same refusal again.
func TestWebReadSiteTheCrawlerRefusesIsNotRetried(t *testing.T) {
	dir := isolateBrowserSlots(t, 1)
	holdAllBrowserSlots(t, dir, 1)
	t.Cleanup(func() {
		webHostedRefusedSites.Lock()
		webHostedRefusedSites.until = map[string]time.Time{}
		webHostedRefusedSites.Unlock()
	})
	s := webReadTestSession(t, strings.Replace(renderNeedingReader, "'incomplete'", "'refused'", 1))
	s.runtime.MachineCapabilityToken = "machine-capability-secret"
	executes := 0
	externalDataTestServer(t, s, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/describe"):
			_, _ = io.WriteString(w, `{"code":0,"data":{"operation_id":"post_firecrawl_scrape","contractRevision":"rev-9","execution_supported":true}}`)
		case strings.HasSuffix(r.URL.Path, "/execute"):
			executes++
			_, _ = io.WriteString(w, `{"code":0,"data":{"status":"FAILED","providerError":{"code":"forbidden","message":"We apologize for the inconvenience but we do not support this site."}}}`)
		}
	})
	for _, address := range []string{"https://www.reddit.com/r/a/comments/1/x/", "https://www.reddit.com/r/a/comments/1/x/.json"} {
		out, err := s.readWebPage(map[string]any{"url": address})
		if err != nil || !strings.Contains(out, "does not support www.reddit.com") || !strings.Contains(out, "do not retry them") {
			t.Fatalf("refusal not told to the Agent: %q %v", out, err)
		}
	}
	if executes != 1 {
		t.Fatalf("the refused site was bought %d times", executes)
	}
}

// A failure that is not about the site (an empty wallet) is neither remembered
// nor reported as a refused site.
func TestWebReadCrawlerFailureThatIsNotARefusalIsRetried(t *testing.T) {
	dir := isolateBrowserSlots(t, 1)
	holdAllBrowserSlots(t, dir, 1)
	s := webReadTestSession(t, strings.Replace(renderNeedingReader, "'incomplete'", "'refused'", 1))
	s.runtime.MachineCapabilityToken = "machine-capability-secret"
	executes := 0
	externalDataTestServer(t, s, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/describe"):
			_, _ = io.WriteString(w, `{"code":0,"data":{"operation_id":"post_firecrawl_scrape","contractRevision":"rev-9","execution_supported":true}}`)
		case strings.HasSuffix(r.URL.Path, "/execute"):
			executes++
			_, _ = io.WriteString(w, `{"code":0,"data":{"status":"FAILED","providerError":{"code":"insufficient_wallet_balance","message":"The wallet is empty"}}}`)
		}
	})
	for i := 0; i < 2; i++ {
		out, err := s.readWebPage(map[string]any{"url": "https://example.org/page"})
		if err != nil || strings.Contains(out, "does not support") {
			t.Fatalf("a wallet failure read as a refused site: %q %v", out, err)
		}
	}
	if executes != 2 {
		t.Fatalf("executes=%d", executes)
	}
}
