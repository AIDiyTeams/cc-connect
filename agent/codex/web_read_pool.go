package codex

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Page reads run in phases so that only the scarce resource, a local headless
// browser, is rationed:
//
//  1. Direct read: Skills-OL web-read.mjs answers from the environment's shared
//     page cache or fetches the page over HTTP. It never starts a browser here
//     (--defer-render); when a page is script-built or refused it exits with
//     webReadRenderNeededExit and saves its fetch. Direct reads share a wide
//     worker pool and never wait on browser renders.
//  2. Render: a page that needs one takes a browser slot. Slots are host-wide
//     file locks, so every bridge on a machine (Test and production share one
//     host) counts against the same limit, and a slot is refused while the host
//     is short of memory. A refused page, or one arriving while every slot is
//     taken, goes to the platform's hosted crawler through Portal ExternalData,
//     which owns the provider contract, the task budget and the usage ledger.
//  3. When no render can be had, the reader returns the directly fetched text,
//     marked incomplete or blocked, rather than a "busy" error.
//
// Concurrent reads of the same address in one bridge wait for the first one and
// then answer from the cache it filled. Each caller still runs its own reader
// process, so receipts stay in the caller's own session scratch.
const webReadRenderNeededExit = 10

var (
	webFetchSlots = make(chan struct{}, webReadEnvInt("TOMAKO_WEB_READ_FETCH_WORKERS", 16, 1, 256))

	webBrowserSlotCount   = webReadEnvInt("TOMAKO_WEB_READ_BROWSER_SLOTS", 2, 0, 32)
	webBrowserLockDir     = defaultWebBrowserLockDir()
	webBrowserMinFreeMB   = webReadEnvInt("TOMAKO_WEB_READ_BROWSER_MIN_FREE_MB", 900, 0, 1<<20)
	webBrowserPoll        = 150 * time.Millisecond
	webBrowserWaitHosted  = 2 * time.Second  // a hosted render is available: overflow quickly
	webBrowserWaitLocally = 40 * time.Second // no hosted render: wait for a local browser
	webHostedRenderBudget = 45 * time.Second
	webReadMemAvailableMB = linuxMemAvailableMB
)

func webReadEnvInt(key string, fallback, min, max int) int {
	value, err := strconv.Atoi(strings.TrimSpace(os.Getenv(key)))
	if err != nil || value < min || value > max {
		return fallback
	}
	return value
}

// defaultWebBrowserLockDir is visible to every bridge service on the host:
// systemd PrivateTmp gives each bridge its own /tmp, but not its own /dev/shm.
func defaultWebBrowserLockDir() string {
	if dir := strings.TrimSpace(os.Getenv("TOMAKO_WEB_READ_BROWSER_LOCK_DIR")); dir != "" {
		return dir
	}
	if runtime.GOOS == "linux" {
		if info, err := os.Stat("/dev/shm"); err == nil && info.IsDir() {
			return "/dev/shm/tomako-web-read-browser"
		}
	}
	return filepath.Join(os.TempDir(), "tomako-web-read-browser")
}

func acquireWebFetchSlot(ctx context.Context) (func(), error) {
	select {
	case webFetchSlots <- struct{}{}:
		return func() { <-webFetchSlots }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// acquireBrowserSlot waits up to wait for a host-wide browser slot.
func acquireBrowserSlot(ctx context.Context, wait time.Duration) (func(), bool) {
	if webBrowserSlotCount <= 0 {
		return nil, false
	}
	deadline := time.Now().Add(wait)
	for {
		if free, known := webReadMemAvailableMB(); !known || free >= webBrowserMinFreeMB {
			if release, ok := tryBrowserSlot(webBrowserLockDir, webBrowserSlotCount); ok {
				return release, true
			}
		}
		if !time.Now().Before(deadline) {
			return nil, false
		}
		select {
		case <-ctx.Done():
			return nil, false
		case <-time.After(webBrowserPoll):
		}
	}
}

func linuxMemAvailableMB() (int, bool) {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return 0, false
	}
	for _, line := range strings.Split(string(data), "\n") {
		if fields := strings.Fields(line); len(fields) >= 2 && fields[0] == "MemAvailable:" {
			kb, err := strconv.Atoi(fields[1])
			return kb / 1024, err == nil
		}
	}
	return 0, false
}

var webReadInflight = struct {
	sync.Mutex
	m map[string]chan struct{}
}{m: map[string]chan struct{}{}}

// joinWebRead makes the first caller for key the leader. Later callers wait
// until the leader finishes (or their context ends) and then read on their own,
// normally from the cache the leader just filled.
func joinWebRead(ctx context.Context, key string) func() {
	webReadInflight.Lock()
	if done, busy := webReadInflight.m[key]; busy {
		webReadInflight.Unlock()
		select {
		case <-done:
		case <-ctx.Done():
		}
		return func() {}
	}
	done := make(chan struct{})
	webReadInflight.m[key] = done
	webReadInflight.Unlock()
	return func() {
		webReadInflight.Lock()
		delete(webReadInflight.m, key)
		webReadInflight.Unlock()
		close(done)
	}
}

func webReadInflightKey(address string) string {
	parsed, err := url.Parse(address)
	if err != nil {
		return address
	}
	parsed.Fragment = ""
	return parsed.String()
}

// webReaderOutputRead reports whether a reader output carries a read page.
func webReaderOutputRead(output string) bool {
	if strings.HasPrefix(output, "[Web page not read]") {
		return false
	}
	var result struct {
		Status string `json:"status"`
	}
	if json.Unmarshal([]byte(output), &result) == nil && result.Status != "" {
		return result.Status == "ok"
	}
	return true
}

// readPage reads one address through the phases above. extra holds the view
// and format flags; render asks for a browser render even when the fetch
// looks complete.
func (s *appServerSession) fetchPage(script, address string, extra []string, render bool, limit int) (string, bool, error) {
	ctx := s.ctx
	defer joinWebRead(ctx, webReadInflightKey(address))()

	base := append([]string{script, address}, extra...)
	renderFlag := "--render=auto"
	if render {
		renderFlag = "--render=always"
	}
	output, truncated, code, err := s.runDirectRead(append(append([]string{}, base...), renderFlag, "--defer-render"), limit, nil)
	if err != nil || code != webReadRenderNeededExit {
		return output, truncated, err
	}
	var need struct {
		Reason string `json:"reason"`
	}
	_ = json.Unmarshal([]byte(output), &need)

	hosted := s.hostedRenderAvailable()
	triedHosted, siteRefused := false, false
	agentFormat := strings.Contains(strings.Join(extra, " "), "--format=agent")
	// noteRefusal tells the Agent that the crawler refuses the whole site, so it
	// stops trying other addresses there and turns to another source. A page a
	// local browser did render needs no note; the directly fetched text of a
	// refused page always gets it.
	noteRefusal := func(output string, rendered bool) string {
		if !siteRefused || !agentFormat || (rendered && webReaderOutputRead(output)) {
			return output
		}
		return webHostedRefusalNote(address) + output
	}
	tryHosted := func() (string, bool, bool) {
		triedHosted = true
		page, err := s.renderHosted(address)
		if err != nil {
			siteRefused = errors.Is(err, errHostedSiteRefused)
			slog.Warn("codex web reader: hosted render failed", "host", webReadHost(address), "error", err)
			return "", false, false
		}
		input, _ := json.Marshal(page)
		output, truncated, _, err := s.runDirectRead(append(append([]string{}, base...), "--hosted-stdin", "--prefetched"), limit, input)
		if err != nil {
			slog.Warn("codex web reader: hosted page unreadable", "host", webReadHost(address), "error", err)
			return "", false, false
		}
		return output, truncated, true
	}

	// A refusal comes from this host's address; a local browser on the same
	// address is rarely let in, so a hosted crawler goes first.
	if need.Reason == "refused" && hosted {
		if output, truncated, ok := tryHosted(); ok && webReaderOutputRead(output) {
			return output, truncated, nil
		}
	}
	// With a hosted crawler a reader never waits long for a local browser: a
	// refused page the crawler could not read rarely opens in a local browser
	// either, and the direct text is the better answer than a long queue.
	wait := webBrowserWaitLocally
	if hosted {
		wait = webBrowserWaitHosted
	}
	if release, ok := acquireBrowserSlot(ctx, wait); ok {
		output, truncated, err := s.runWebReader(append(append([]string{}, base...), renderFlag, "--prefetched"), limit)
		release()
		if err == nil && (webReaderOutputRead(output) || !hosted || triedHosted) {
			return noteRefusal(output, true), truncated, nil
		}
		if err != nil {
			slog.Warn("codex web reader: browser render failed", "host", webReadHost(address), "error", err)
		}
	}
	if hosted && !triedHosted {
		if output, truncated, ok := tryHosted(); ok {
			return output, truncated, nil
		}
	}
	if ctx.Err() != nil {
		return "", false, ctx.Err()
	}
	// No render could be had: the directly fetched text, which the reader marks
	// as incomplete or blocked, is still the honest answer.
	output, truncated, _, err = s.runDirectRead(append(append([]string{}, base...), "--render=never", "--prefetched"), limit, nil)
	if err != nil {
		return "", false, err
	}
	if agentFormat {
		output = "[No browser render was available for this page; this is the directly fetched text.]\n" + output
	}
	return noteRefusal(output, false), truncated, nil
}

func webHostedRefusalNote(address string) string {
	host := webReadHost(address)
	return "[Tomako's hosted crawler does not support " + host + ", and the site refuses this server's own address. " +
		"Other addresses on the same site (another subdomain such as old. or m., a .json or API endpoint, another post or page) will be refused the same way: do not retry them. " +
		"Use what search results already show, find the same facts in another source, or say that this page could not be read.]\n"
}

// runDirectRead runs one reader process that never starts a browser, on the
// wide direct-read pool.
func (s *appServerSession) runDirectRead(args []string, limit int, stdin []byte) (string, bool, int, error) {
	release, err := acquireWebFetchSlot(s.ctx)
	if err != nil {
		return "", false, 0, err
	}
	defer release()
	return s.runWebReaderProcess(args, limit, stdin)
}

func webReadHost(address string) string {
	if parsed, err := url.Parse(address); err == nil {
		return parsed.Hostname()
	}
	return ""
}
