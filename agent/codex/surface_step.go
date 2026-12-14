package codex

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	_ "image/png" // the browser helper's screenshots are PNG or JPEG
	"io"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/chenhg5/cc-connect/core"
)

// A surface step is one step of a browser or Mac app the Agent drives, shown in
// the conversation as a card: the model's own step title, the browser or app, and
// a screenshot taken right after the step. Everything here comes from typed tool
// items: the tool's server and name, its structured arguments and the result's
// _meta, never from interpreting text the model or a page wrote.
const (
	surfaceStepKind          = "surface_step"
	desktopBrowserMCPServer  = "tomako_desktop_browser"
	desktopComputerMCPServer = "tomako_desktop_computer"
	stepShotsDirEnv          = "TOMAKO_STEP_SHOTS_DIR"
	stepMetaKey              = "tomako/step"
	stepTitleLimit           = 80
	stepSurfaceNameLimit     = 60
	stepShotMaxSide          = 1280
	stepShotQuality          = 70
	browserTitleDescription  = "Short user-facing description of what this step is doing, in the user's language. A few words in present-progressive form, such as '正在填写注册表单' or 'Comparing prices'. Not the tool name."
)

var (
	// chromeRunEndWait caps how long the turn's completion waits for the last
	// Chrome screenshot; chromeShotTimeout bounds one capture helper run.
	chromeRunEndWait  = 3 * time.Second
	chromeShotTimeout = 15 * time.Second
	// A browser step waits this long at most for a capture still holding the page.
	chromeCaptureQueueWait = 10 * time.Second

	stepActionPattern     = regexp.MustCompile(`^[a-z_]{1,32}$`)
	stepSurfaceKeyPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,80}$`)
	stepShotPattern       = regexp.MustCompile(`^(local|cloud):[A-Za-z0-9-]{8,64}$`)
	stepShotIDPattern     = regexp.MustCompile(`^[A-Za-z0-9-]{8,64}$`)
	bundleIDPattern       = regexp.MustCompile(`^[A-Za-z0-9-]+(\.[A-Za-z0-9-]+)+$`)
)

type surfaceStep struct {
	Title, Action, Surface, SurfaceKey, SurfaceName, URL, Shot string
}

func (st surfaceStep) activity(status string) *core.PublicActivity {
	return &core.PublicActivity{Kind: surfaceStepKind, Status: status, Title: st.Title, Action: st.Action,
		Surface: st.Surface, SurfaceKey: st.SurfaceKey, SurfaceName: st.SurfaceName, URL: st.URL, Shot: st.Shot}
}

// cleanStepText turns control characters into spaces (or drops them), trims and
// cuts to limit code points. An empty result means "omit".
func cleanStepText(raw string, limit int, controlsAsSpace bool) string {
	raw = strings.ToValidUTF8(raw, "")
	var b strings.Builder
	for _, r := range raw {
		if unicode.IsControl(r) || r == ' ' || r == ' ' {
			if controlsAsSpace {
				b.WriteRune(' ')
			}
			continue
		}
		b.WriteRune(r)
	}
	text := strings.TrimSpace(b.String())
	if utf8.RuneCountInString(text) > limit {
		text = strings.TrimSpace(string([]rune(text)[:limit]))
	}
	return text
}

func cleanStepTitle(raw any) string {
	text, _ := raw.(string)
	return cleanStepText(text, stepTitleLimit, true)
}

func cleanSurfaceName(raw string) string {
	return cleanStepText(raw, stepSurfaceNameLimit, false)
}

// appSurfaceKey groups the steps of one app: its bundle id, or else its lowercased
// name with spaces as '-'. A name with no ASCII key characters gets a stable hash.
func appSurfaceKey(name string) string {
	name = strings.TrimSpace(name)
	if bundleIDPattern.MatchString(name) && len(name) <= 80 {
		return name
	}
	lowered := strings.ToLower(strings.Join(strings.Fields(name), "-"))
	var b strings.Builder
	for _, r := range lowered {
		if r < utf8.RuneSelf && (r == '-' || r == '.' || r == '_' || r >= 'a' && r <= 'z' || r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	key := strings.Trim(b.String(), "-")
	if key != "" && key == lowered && len(key) <= 80 {
		return key
	}
	if lowered == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(lowered))
	return "app-" + hex.EncodeToString(sum[:6])
}

// stepURL applies the same rule as other public receipts: a public http(s) page
// without credentials or query values; the fragment is local.
func stepURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > 2048 {
		return ""
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.User != nil || parsed.RawQuery != "" || !isPublicHostname(parsed.Hostname()) ||
		(parsed.Scheme != "https" && parsed.Scheme != "http") {
		return ""
	}
	parsed.Fragment = ""
	parsed.RawFragment = ""
	return strings.TrimSpace(parsed.String())
}

// mcpSurfaceStep recognises the desktop's built-in browser and Mac app servers.
// Every other MCP server yields nil and keeps today's trace.
func mcpSurfaceStep(server, tool string, arguments any) *surfaceStep {
	args, _ := arguments.(map[string]any)
	step := surfaceStep{}
	switch server {
	case desktopBrowserMCPServer:
		action, ok := strings.CutPrefix(tool, "browser_")
		if !ok {
			return nil
		}
		step.Action, step.Surface, step.SurfaceKey = action, "builtin", "builtin"
	case desktopComputerMCPServer:
		app := ""
		switch {
		case strings.HasPrefix(tool, "app_"):
			step.Action = strings.TrimPrefix(tool, "app_")
			app, _ = args["app"].(string)
		case tool == "computer_open_app":
			step.Action = "open_app"
			app, _ = args["name"].(string)
		case tool == "computer_screenshot":
			step.Action = "screenshot"
			step.SurfaceKey = "screen"
		default:
			return nil
		}
		step.Surface = "app"
		if app = strings.TrimSpace(app); app != "" {
			step.SurfaceKey = appSurfaceKey(app)
			if !bundleIDPattern.MatchString(app) {
				step.SurfaceName = cleanSurfaceName(app)
			}
		}
	default:
		return nil
	}
	if !stepActionPattern.MatchString(step.Action) {
		return nil
	}
	if !stepSurfaceKeyPattern.MatchString(step.SurfaceKey) {
		step.SurfaceKey = ""
	}
	step.Title = cleanStepTitle(args["title"])
	return &step
}

// stepMeta reads the desktop's result._meta["tomako/step"]. The model never sees
// _meta; it carries only references, never image bytes.
type stepMeta struct{ shot, url, app, bundleID string }

func parseStepMeta(result any) stepMeta {
	r, _ := result.(map[string]any)
	meta, _ := r["_meta"].(map[string]any)
	step, _ := meta[stepMetaKey].(map[string]any)
	text := func(key string) string {
		value, _ := step[key].(string)
		return strings.TrimSpace(value)
	}
	out := stepMeta{app: cleanSurfaceName(text("app"))}
	// Steps on this Mac are only ever stored on this Mac.
	if shot := text("shot"); stepShotPattern.MatchString(shot) && strings.HasPrefix(shot, "local:") {
		out.shot = shot
	}
	out.url = stepURL(text("url"))
	if bundle := text("bundleId"); bundleIDPattern.MatchString(bundle) && stepSurfaceKeyPattern.MatchString(bundle) {
		out.bundleID = bundle
	}
	return out
}

func (m stepMeta) apply(step *surfaceStep) {
	step.Shot = m.shot
	if step.Surface == "builtin" && m.url != "" {
		step.URL = m.url
	}
	if step.Surface == "app" {
		if m.bundleID != "" {
			step.SurfaceKey = m.bundleID
		} else if step.SurfaceKey == "" || step.SurfaceKey == "screen" {
			if key := appSurfaceKey(m.app); key != "" {
				step.SurfaceKey = key
			}
		}
		if m.app != "" {
			step.SurfaceName = m.app
		}
	}
}

// browser tool (cloud browser and the person's Chrome)

const (
	browserPathChrome = "local-chrome"
	browserPathCloud  = "cloud"
)

// browserStepAction maps the helper's action onto the step vocabulary.
func browserStepAction(action string) string {
	switch action {
	case "click-coordinate":
		return "click"
	}
	return strings.ReplaceAll(action, "-", "_")
}

// chromeRunShotAction says whether a page is worth one screenshot after a run
// ending with this step: not after the page was closed or handed to the person
// (they may be typing something private), and not twice after a screenshot.
func chromeRunShotAction(action string) bool {
	switch action {
	case "close", "control", "screenshot", "tab", "status":
		return false
	}
	return true
}

func surfaceForBrowserPath(path string) string {
	if path == browserPathChrome {
		return "chrome"
	}
	return "cloud"
}

// providerBrowserPath reads the path that actually served a step: the helper's
// typed provider when it reports one, else the fixed header the helper writes
// for open ("用户本机 Chrome" / "云浏览器 <provider>").
func providerBrowserPath(provider, action, text string) string {
	switch strings.TrimSpace(provider) {
	case "local-chrome":
		return browserPathChrome
	case "browser-use", "browserbase", "cloud":
		return browserPathCloud
	}
	if action == "open" {
		first, _, _ := strings.Cut(text, "\n")
		switch {
		case strings.HasPrefix(first, "用户本机 Chrome"):
			return browserPathChrome
		case strings.HasPrefix(first, "云浏览器"):
			return browserPathCloud
		}
	}
	return ""
}

type browserStepResult struct {
	path, shot, url string
}

type surfaceStepState struct {
	step      surfaceStep
	chrome    bool
	returned  bool
	capturing bool
	lateShot  string
}

type chromeCapture struct {
	done   chan struct{}
	cancel context.CancelFunc
}

// surfaceStepTracker caches each step's start fields until it returns, the
// conversation's browser path, the current run of Chrome steps and its capture.
type surfaceStepTracker struct {
	mu          sync.Mutex
	steps       map[string]*surfaceStepState
	results     map[string]browserStepResult
	appKeys     map[string][2]string // lowercased app argument -> bundle id, display name
	browserPath string
	runLast     string // item id of the last Chrome step of the running run
	capture     *chromeCapture
	gen         uint64
}

// pathForLocked resolves which browser a tomako_browser call drives before it runs.
func (t *surfaceStepTracker) pathForLocked(args map[string]any) string {
	if path, _ := args["path"].(string); path == browserPathChrome || path == browserPathCloud {
		action, _ := args["action"].(string)
		if action == "open" || action == "tabs" {
			return path
		}
	}
	if tab, _ := args["tab"].(string); args["action"] == "open" && strings.TrimSpace(tab) != "" {
		return browserPathChrome
	}
	if args["action"] == "tabs" {
		return browserPathChrome // tabs without path lists the person's Chrome
	}
	if t.browserPath != "" {
		return t.browserPath
	}
	return browserPathCloud
}

// pathDecidedLocked tells whether pathForLocked knows the browser rather than falling back to the cloud.
func (t *surfaceStepTracker) pathDecidedLocked(args map[string]any) bool {
	if t.browserPath != "" {
		return true
	}
	if path, _ := args["path"].(string); (path == browserPathChrome || path == browserPathCloud) && args["action"] == "open" {
		return true
	}
	tab, _ := args["tab"].(string)
	return args["action"] == "open" && strings.TrimSpace(tab) != ""
}

func (t *surfaceStepTracker) pathFor(args map[string]any) string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.pathForLocked(args)
}

func (t *surfaceStepTracker) storeResult(id string, result browserStepResult) {
	if id == "" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.results == nil {
		t.results = map[string]browserStepResult{}
	}
	t.results[id] = result
}

// resetTurn forgets steps of an earlier turn; the conversation's browser path stays.
func (t *surfaceStepTracker) resetTurn() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.steps, t.results, t.runLast = nil, nil, ""
}

func (s *appServerSession) browserSurfaceStepLocked(args map[string]any) *surfaceStep {
	action, _ := args["action"].(string)
	// Asking for the browser's state or its tab list touches no page, so it is not a step.
	if action == "" || action == "status" || action == "tabs" {
		return nil
	}
	action = browserStepAction(action)
	if !stepActionPattern.MatchString(action) {
		return nil
	}
	surface := surfaceForBrowserPath(s.surfaceSteps.pathForLocked(args))
	return &surfaceStep{Title: cleanStepTitle(args["title"]), Action: action, Surface: surface, SurfaceKey: surface}
}

// surfaceStepStarted caches a step's start fields and returns its running receipt.
// A tool item that is not a Chrome step ends the current run of Chrome steps.
func (s *appServerSession) surfaceStepStarted(itemType, itemID string, item map[string]any) *core.PublicActivity {
	tool, _ := item["tool"].(string)
	args, _ := item["arguments"].(map[string]any)
	t := &s.surfaceSteps
	t.mu.Lock()
	var step *surfaceStep
	neutral, silent := false, false
	switch itemType {
	case "mcpToolCall":
		server, _ := item["server"].(string)
		step = mcpSurfaceStep(server, tool, args)
		if step != nil && step.Surface == "app" {
			if known, ok := t.appKeys[strings.ToLower(strings.TrimSpace(appArgument(tool, args)))]; ok {
				step.SurfaceKey, step.SurfaceName = known[0], known[1]
			}
		}
	case "dynamicToolCall":
		if tool == browserToolName {
			step = s.browserSurfaceStepLocked(args)
			neutral = step == nil
			// Before the conversation's first step has said which browser served it, the browser is unknown:
			// the card appears when that step returns rather than naming a guess while it runs.
			silent = step != nil && !t.pathDecidedLocked(args)
		}
	}
	chrome := step != nil && step.Surface == "chrome"
	ended := ""
	if !chrome && !neutral && t.runLast != "" {
		ended, t.runLast = t.runLast, ""
	}
	if step != nil && itemID != "" {
		if t.steps == nil {
			t.steps = map[string]*surfaceStepState{}
		}
		t.steps[itemID] = &surfaceStepState{step: *step, chrome: chrome}
		if chrome {
			t.runLast = itemID
		}
	}
	t.mu.Unlock()
	if ended != "" {
		s.beginChromeRunCapture(ended)
	}
	if step == nil || silent {
		return nil
	}
	return step.activity("running")
}

func appArgument(tool string, args map[string]any) string {
	key := "app"
	if tool == "computer_open_app" {
		key = "name"
	}
	value, _ := args[key].(string)
	return value
}

// surfaceStepCompleted returns the returned receipt, repeating the start fields.
func (s *appServerSession) surfaceStepCompleted(itemType, itemID string, item map[string]any) *core.PublicActivity {
	t := &s.surfaceSteps
	t.mu.Lock()
	defer t.mu.Unlock()
	state := t.steps[itemID]
	result, hasResult := t.results[itemID]
	delete(t.results, itemID)
	if state == nil {
		return nil
	}
	step := state.step
	switch itemType {
	case "mcpToolCall":
		meta := parseStepMeta(item["result"])
		meta.apply(&step)
		if step.Surface == "app" && meta.bundleID != "" {
			tool, _ := item["tool"].(string)
			args, _ := item["arguments"].(map[string]any)
			if name := strings.ToLower(strings.TrimSpace(appArgument(tool, args))); name != "" {
				if t.appKeys == nil {
					t.appKeys = map[string][2]string{}
				}
				t.appKeys[name] = [2]string{step.SurfaceKey, step.SurfaceName}
			}
		}
		delete(t.steps, itemID)
		return step.activity("returned")
	case "dynamicToolCall":
	default:
		return nil
	}
	if hasResult {
		if result.path != "" {
			step.Surface = surfaceForBrowserPath(result.path)
			step.SurfaceKey = step.Surface
			t.browserPath = result.path
		}
		if (step.Surface == "chrome") == strings.HasPrefix(result.shot, "local:") {
			step.Shot = result.shot
		}
		if result.url != "" {
			step.URL = result.url
		}
	}
	args, _ := item["arguments"].(map[string]any)
	path, _ := args["path"].(string)
	tab, _ := args["tab"].(string)
	if status, _ := item["status"].(string); status == "completed" && step.Action == "open" && (!hasResult || result.path == "") &&
		(path != "" || strings.TrimSpace(tab) != "") {
		// An open that named its browser decides where later steps run.
		if step.Surface == "chrome" {
			t.browserPath = browserPathChrome
		} else {
			t.browserPath = browserPathCloud
		}
	}
	if step.Shot == "" && state.lateShot != "" {
		step.Shot = state.lateShot
	}
	chrome := step.Surface == "chrome"
	if chrome && !state.chrome && t.runLast == "" {
		t.runLast = itemID
	}
	if !chrome && t.runLast == itemID {
		t.runLast = ""
	}
	state.step, state.chrome, state.returned = step, chrome, true
	if t.runLast != itemID && !state.capturing {
		delete(t.steps, itemID)
	}
	return step.activity("returned")
}

// stepShotsDir is the local screenshot store; only a local Agent has one.
func (s *appServerSession) stepShotsDir() string {
	dir := ""
	for _, entry := range s.extraEnv {
		if value, ok := strings.CutPrefix(entry, stepShotsDirEnv+"="); ok {
			dir = value
		}
	}
	if dir == "" {
		dir = os.Getenv(stepShotsDirEnv)
	}
	dir = strings.TrimSpace(dir)
	if dir == "" || !filepath.IsAbs(dir) {
		return ""
	}
	if info, err := os.Stat(dir); err != nil || !info.IsDir() {
		return ""
	}
	return dir
}

// beginChromeRunCapture takes one screenshot of the person's Chrome after a run of
// steps ended, in the background, and attaches it to the run's last step.
func (s *appServerSession) beginChromeRunCapture(id string) {
	dir := s.stepShotsDir()
	t := &s.surfaceSteps
	t.mu.Lock()
	state := t.steps[id]
	if dir == "" || state == nil || !chromeRunShotAction(state.step.Action) || state.step.Shot != "" || state.lateShot != "" {
		if state != nil && state.returned && !state.capturing {
			delete(t.steps, id)
		}
		t.mu.Unlock()
		return
	}
	state.capturing = true
	parent := s.ctx
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	capture := &chromeCapture{done: make(chan struct{}), cancel: cancel}
	t.capture = capture
	gen := t.gen
	t.mu.Unlock()
	go func() {
		defer close(capture.done)
		defer cancel()
		shot, err := s.takeChromeShot(ctx, dir)
		if err != nil && ctx.Err() == nil {
			slog.Debug("codex appserver: chrome step screenshot skipped", "error", err)
		}
		s.finishChromeRunCapture(capture, id, gen, shot)
	}()
}

func (s *appServerSession) finishChromeRunCapture(capture *chromeCapture, id string, gen uint64, shot string) {
	t := &s.surfaceSteps
	t.mu.Lock()
	if t.capture == capture {
		t.capture = nil
	}
	state := t.steps[id]
	if state == nil || gen != t.gen {
		t.mu.Unlock()
		return
	}
	state.capturing = false
	if shot == "" || !state.returned {
		state.lateShot = shot
		if state.returned {
			delete(t.steps, id)
		}
		t.mu.Unlock()
		return
	}
	delete(t.steps, id)
	step := state.step
	step.Shot = shot
	t.mu.Unlock()
	s.emit(core.Event{Type: core.EventToolResult, TraceID: id, ToolName: browserToolName, PublicActivity: step.activity("returned")})
}

// endChromeRunForTurn runs before the turn's completion is reported: a run still
// open gets its screenshot within chromeRunEndWait, or none. Late results are dropped.
func (s *appServerSession) endChromeRunForTurn(capture bool) {
	t := &s.surfaceSteps
	t.mu.Lock()
	ended := t.runLast
	t.runLast = ""
	t.mu.Unlock()
	if capture && ended != "" {
		s.beginChromeRunCapture(ended)
	}
	t.mu.Lock()
	pending := t.capture
	t.mu.Unlock()
	if pending != nil && capture {
		timer := time.NewTimer(chromeRunEndWait)
		select {
		case <-pending.done:
		case <-timer.C:
		}
		timer.Stop()
	}
	t.mu.Lock()
	t.gen++
	if t.capture != nil {
		t.capture.cancel()
		t.capture = nil
	}
	t.steps, t.results = nil, nil
	t.mu.Unlock()
}

// waitForChromeCapture keeps browser calls in order: a capture still running
// reads the conversation's page, so the next browser step waits for it briefly.
func (s *appServerSession) waitForChromeCapture() {
	t := &s.surfaceSteps
	t.mu.Lock()
	pending := t.capture
	t.mu.Unlock()
	if pending == nil {
		return
	}
	timer := time.NewTimer(chromeCaptureQueueWait)
	defer timer.Stop()
	select {
	case <-pending.done:
	case <-timer.C:
		pending.cancel()
		<-pending.done
	}
}

// takeChromeShot asks the browser helper for one screenshot of the conversation's
// page, the same way the model's screenshot action does, and stores it locally.
func (s *appServerSession) takeChromeShot(ctx context.Context, dir string) (string, error) {
	call, err := s.prepareBrowserToolCall(ctx, chromeShotTimeout, map[string]any{"action": "screenshot"})
	if err != nil {
		return "", err
	}
	result, err := call.run()
	if err != nil {
		return "", err
	}
	if result.ImagePath == "" {
		return "", errors.New("the helper returned no screenshot")
	}
	id, err := saveStepShot(dir, result.ImagePath)
	if err != nil {
		return "", err
	}
	return "local:" + id, nil
}

// saveStepShot copies a PNG or JPEG screenshot into the local store as a JPEG
// whose longest side is at most stepShotMaxSide, readable only by this user.
func saveStepShot(dir, source string) (string, error) {
	file, err := os.Open(source)
	if err != nil {
		return "", err
	}
	defer file.Close()
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() || info.Size() > browserToolImageLimit {
		return "", errors.New("the screenshot is not a readable image file")
	}
	data, err := io.ReadAll(io.LimitReader(file, browserToolImageLimit+1))
	if err != nil {
		return "", err
	}
	config, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return "", fmt.Errorf("decode screenshot: %w", err)
	}
	if format != "jpeg" || max(config.Width, config.Height) > stepShotMaxSide {
		img, _, err := image.Decode(bytes.NewReader(data))
		if err != nil {
			return "", fmt.Errorf("decode screenshot: %w", err)
		}
		var out bytes.Buffer
		if err := jpeg.Encode(&out, downscaleImage(img, stepShotMaxSide), &jpeg.Options{Quality: stepShotQuality}); err != nil {
			return "", fmt.Errorf("encode screenshot: %w", err)
		}
		data = out.Bytes()
	}
	id, err := newStepShotID()
	if err != nil {
		return "", err
	}
	path := filepath.Join(dir, id+".jpg")
	target, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	if _, err := target.Write(data); err != nil {
		target.Close()
		os.Remove(path)
		return "", err
	}
	if err := target.Close(); err != nil {
		os.Remove(path)
		return "", err
	}
	return id, nil
}

// downscaleImage averages source pixels into a box per target pixel.
func downscaleImage(src image.Image, maxSide int) image.Image {
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w <= maxSide && h <= maxSide {
		return src
	}
	nw, nh := maxSide, maxSide
	if w >= h {
		nh = max(1, (h*maxSide+w/2)/w)
	} else {
		nw = max(1, (w*maxSide+h/2)/h)
	}
	dst := image.NewRGBA(image.Rect(0, 0, nw, nh))
	for y := 0; y < nh; y++ {
		y0, y1 := b.Min.Y+y*h/nh, b.Min.Y+(y+1)*h/nh
		if y1 <= y0 {
			y1 = y0 + 1
		}
		for x := 0; x < nw; x++ {
			x0, x1 := b.Min.X+x*w/nw, b.Min.X+(x+1)*w/nw
			if x1 <= x0 {
				x1 = x0 + 1
			}
			var r, g, bl, a, n uint64
			for sy := y0; sy < y1; sy++ {
				for sx := x0; sx < x1; sx++ {
					cr, cg, cb, ca := src.At(sx, sy).RGBA()
					r, g, bl, a, n = r+uint64(cr), g+uint64(cg), bl+uint64(cb), a+uint64(ca), n+1
				}
			}
			i := dst.PixOffset(x, y)
			dst.Pix[i], dst.Pix[i+1], dst.Pix[i+2], dst.Pix[i+3] = uint8(r/n>>8), uint8(g/n>>8), uint8(bl/n>>8), uint8(a/n>>8)
		}
	}
	return dst
}

func newStepShotID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	h := hex.EncodeToString(b[:])
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32], nil
}
