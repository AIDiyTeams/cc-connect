package codex

import (
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestSurfaceStepTitleIsCleaned(t *testing.T) {
	if got := cleanStepTitle("  正在填写\n注册\t表单\x00 "); got != "正在填写 注册 表单" {
		t.Fatalf("got %q", got)
	}
	long := strings.Repeat("长", 100)
	if got := cleanStepTitle(long); len([]rune(got)) != 80 {
		t.Fatalf("title must be cut to 80 code points, got %d", len([]rune(got)))
	}
	for _, raw := range []any{nil, 42, "   ", "\n\x01"} {
		if got := cleanStepTitle(raw); got != "" {
			t.Fatalf("%v: a missing title is omitted, got %q", raw, got)
		}
	}
	if got := cleanSurfaceName("Fin\x07der"); got != "Finder" {
		t.Fatalf("surface name strips control characters: %q", got)
	}
}

func TestSurfaceStepMetaKeepsOnlyLocalReferences(t *testing.T) {
	result := map[string]any{"content": []any{}, "_meta": map[string]any{stepMetaKey: map[string]any{
		"shot": "local:1b4e28ba-2fa1-41d2-883f-0016d3cca427", "url": "https://example.com/a?token=x", "app": "Finder\n", "bundleId": "com.apple.finder"}}}
	meta := parseStepMeta(result)
	if meta.shot != "local:1b4e28ba-2fa1-41d2-883f-0016d3cca427" || meta.url != "" || meta.app != "Finder" || meta.bundleID != "com.apple.finder" {
		t.Fatalf("meta=%+v", meta)
	}
	for _, shot := range []string{"cloud:1b4e28ba-2fa1", "local:../../etc", "local:short", "file:/tmp/a.jpg"} {
		result["_meta"].(map[string]any)[stepMetaKey].(map[string]any)["shot"] = shot
		if got := parseStepMeta(result).shot; got != "" {
			t.Fatalf("%s must be refused, got %q", shot, got)
		}
	}
	if got := parseStepMeta(map[string]any{"content": []any{}}); got != (stepMeta{}) {
		t.Fatalf("no _meta, no fields: %+v", got)
	}
}

func surfaceTestSession(t *testing.T) *appServerSession {
	t.Helper()
	s := &appServerSession{events: make(chan core.Event, 16)}
	s.alive.Store(true)
	return s
}

func nextActivity(t *testing.T, s *appServerSession) (core.Event, *core.PublicActivity) {
	t.Helper()
	select {
	case event := <-s.events:
		return event, event.PublicActivity
	case <-time.After(5 * time.Second):
		t.Fatal("no event")
	}
	return core.Event{}, nil
}

func TestDesktopBrowserStepRepeatsStartFieldsOnReturn(t *testing.T) {
	s := surfaceTestSession(t)
	s.handleItemStarted(map[string]any{"type": "mcpToolCall", "id": "m1", "server": desktopBrowserMCPServer, "tool": "browser_click",
		"arguments": map[string]any{"ref": "12", "title": "正在点击\n注册按钮"}})
	_, running := nextActivity(t, s)
	want := core.PublicActivity{Kind: "surface_step", Status: "running", Title: "正在点击 注册按钮", Action: "click", Surface: "builtin", SurfaceKey: "builtin"}
	if running == nil || *running != want {
		t.Fatalf("running=%+v", running)
	}
	s.handleItemCompleted(map[string]any{"type": "mcpToolCall", "id": "m1", "server": desktopBrowserMCPServer, "tool": "browser_click",
		"status": "completed", "result": map[string]any{"content": []any{map[string]any{"type": "text", "text": strings.Repeat("x", 900)}},
			"_meta": map[string]any{stepMetaKey: map[string]any{"shot": "local:1b4e28ba-2fa1-41d2-883f-0016d3cca427", "url": "https://example.com/signup#top"}}}})
	event, returned := nextActivity(t, s)
	want.Status, want.Shot, want.URL = "returned", "local:1b4e28ba-2fa1-41d2-883f-0016d3cca427", "https://example.com/signup"
	if returned == nil || *returned != want {
		t.Fatalf("returned=%+v", returned)
	}
	if len(event.ToolResult) > 510 {
		t.Fatal("the raw result keeps its truncation")
	}
	if len(s.surfaceSteps.steps) != 0 {
		t.Fatal("the start cache is cleaned up")
	}
}

func TestAppStepTakesItsKeyFromTheTargetApp(t *testing.T) {
	s := surfaceTestSession(t)
	s.handleItemStarted(map[string]any{"type": "mcpToolCall", "id": "a1", "server": desktopComputerMCPServer, "tool": "app_set_value",
		"arguments": map[string]any{"app": "Finder", "id": "3", "value": "x", "title": "Renaming the file"}})
	_, running := nextActivity(t, s)
	if running == nil || running.Action != "set_value" || running.Surface != "app" || running.SurfaceKey != "finder" || running.SurfaceName != "Finder" {
		t.Fatalf("running=%+v", running)
	}
	s.handleItemCompleted(map[string]any{"type": "mcpToolCall", "id": "a1", "server": desktopComputerMCPServer, "tool": "app_set_value",
		"arguments": map[string]any{"app": "Finder"}, "status": "completed",
		"result": map[string]any{"content": []any{}, "_meta": map[string]any{stepMetaKey: map[string]any{"app": "Finder", "bundleId": "com.apple.finder"}}}})
	_, returned := nextActivity(t, s)
	if returned == nil || returned.Status != "returned" || returned.Title != "Renaming the file" || returned.SurfaceKey != "com.apple.finder" || returned.SurfaceName != "Finder" || returned.Shot != "" {
		t.Fatalf("returned=%+v", returned)
	}
	s.handleItemStarted(map[string]any{"type": "mcpToolCall", "id": "a2", "server": desktopComputerMCPServer, "tool": "app_inspect",
		"arguments": map[string]any{"app": "finder"}})
	if _, next := nextActivity(t, s); next == nil || next.SurfaceKey != "com.apple.finder" || next.Title != "" {
		t.Fatalf("a later step on the same app keeps its card: %+v", next)
	}
	s.handleItemStarted(map[string]any{"type": "mcpToolCall", "id": "a3", "server": desktopComputerMCPServer, "tool": "computer_open_app",
		"arguments": map[string]any{"name": "com.apple.Notes"}})
	if _, opened := nextActivity(t, s); opened == nil || opened.Action != "open_app" || opened.SurfaceKey != "com.apple.Notes" || opened.SurfaceName != "" {
		t.Fatalf("opened=%+v", opened)
	}
	if key := appSurfaceKey("微信"); !stepSurfaceKeyPattern.MatchString(key) || key != appSurfaceKey("微信") {
		t.Fatalf("a non-ASCII name gets a stable valid key: %q", key)
	}
}

func TestOtherMCPServersSendNoSurfaceStep(t *testing.T) {
	s := surfaceTestSession(t)
	for i, call := range [][2]string{{"github", "browser_click"}, {"tomako_desktop_computer", "computer_click"}, {desktopBrowserMCPServer, "open"}} {
		id := "o" + string(rune('0'+i))
		s.handleItemStarted(map[string]any{"type": "mcpToolCall", "id": id, "server": call[0], "tool": call[1],
			"arguments": map[string]any{"title": "Doing it"}})
		if _, activity := nextActivity(t, s); activity != nil {
			t.Fatalf("%v: running activity %+v", call, activity)
		}
		s.handleItemCompleted(map[string]any{"type": "mcpToolCall", "id": id, "server": call[0], "tool": call[1], "status": "completed",
			"result": map[string]any{"_meta": map[string]any{stepMetaKey: map[string]any{"shot": "local:1b4e28ba-2fa1-41d2-883f-0016d3cca427"}}}})
		if _, activity := nextActivity(t, s); activity != nil {
			t.Fatalf("%v: returned activity %+v", call, activity)
		}
	}
}

func TestBrowserToolTitleIsForTheCardOnly(t *testing.T) {
	body, err := browserToolInput(map[string]any{"action": "click", "ref": "4", "title": "正在点击登录"})
	if err != nil || strings.Contains(string(body), "title") {
		t.Fatalf("title must not reach the helper: %s %v", body, err)
	}
	props := browserDynamicTool()["inputSchema"].(map[string]any)["properties"].(map[string]any)
	if props["title"].(map[string]any)["description"] != browserTitleDescription {
		t.Fatal("schema offers title")
	}
}

func TestCloudBrowserStepCarriesThePortalShot(t *testing.T) {
	s := surfaceTestSession(t)
	s.handleItemStarted(map[string]any{"type": "dynamicToolCall", "id": "b1", "tool": browserToolName,
		"arguments": map[string]any{"action": "open", "path": "cloud", "taskName": "t", "title": "Opening pricing"}})
	if _, running := nextActivity(t, s); running == nil || running.Surface != "cloud" || running.SurfaceKey != "cloud" || running.Action != "open" {
		t.Fatalf("running=%+v", running)
	}
	args := map[string]any{"action": "open", "path": "cloud"}
	s.surfaceSteps.storeResult("b1", s.browserStepResult(args, browserToolResult{Text: "云浏览器 browser-use；新开了一个标签页", Shot: "0f8fad5b-d9cb-469f"}))
	s.handleItemCompleted(map[string]any{"type": "dynamicToolCall", "id": "b1", "tool": browserToolName, "status": "completed", "arguments": args, "contentItems": []any{}})
	if _, returned := nextActivity(t, s); returned == nil || returned.Shot != "cloud:0f8fad5b-d9cb-469f" || returned.Title != "Opening pricing" || returned.Status != "returned" {
		t.Fatalf("returned=%+v", returned)
	}
	// status is not a step; a later click continues on the remembered cloud browser.
	s.handleItemStarted(map[string]any{"type": "dynamicToolCall", "id": "b2", "tool": browserToolName, "arguments": map[string]any{"action": "status"}})
	if _, activity := nextActivity(t, s); activity != nil {
		t.Fatalf("status=%+v", activity)
	}
	s.handleItemStarted(map[string]any{"type": "dynamicToolCall", "id": "b3", "tool": browserToolName, "arguments": map[string]any{"action": "click-coordinate"}})
	if _, activity := nextActivity(t, s); activity == nil || activity.Surface != "cloud" || activity.Action != "click" {
		t.Fatalf("click=%+v", activity)
	}
}

func writeTestPNG(t *testing.T, path string, w, h int) {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y += 7 {
		for x := 0; x < w; x++ {
			img.Set(x, y, color.RGBA{200, 30, 30, 255})
		}
	}
	file, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := png.Encode(file, img); err != nil {
		t.Fatal(err)
	}
}

func checkStoredShot(t *testing.T, dir, shot string) {
	t.Helper()
	id, ok := strings.CutPrefix(shot, "local:")
	if !ok || !stepShotPattern.MatchString(shot) {
		t.Fatalf("shot=%q", shot)
	}
	path := filepath.Join(dir, id+".jpg")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("stored shot: %v %v", info, err)
	}
	file, _ := os.Open(path)
	defer file.Close()
	config, err := jpeg.DecodeConfig(file)
	if err != nil || max(config.Width, config.Height) != stepShotMaxSide {
		t.Fatalf("stored shot must be a JPEG at most %d px: %+v %v", stepShotMaxSide, config, err)
	}
}

// chromeShotSession runs a fake browser helper that counts its calls and answers
// every screenshot with a large PNG.
func chromeShotSession(t *testing.T, shotsDir string) (*appServerSession, string) {
	t.Helper()
	if _, err := exec.LookPath("node"); err != nil {
		t.Skip("node not installed")
	}
	image := filepath.Join(t.TempDir(), "page.png")
	writeTestPNG(t, image, 2560, 1600)
	calls := filepath.Join(t.TempDir(), "calls")
	// Like the real helper, every screenshot is a new file in its own temporary folder.
	helper := `import {appendFileSync, copyFileSync, mkdtempSync} from 'node:fs';
import {join, dirname} from 'node:path';
let stdin = '';
for await (const chunk of process.stdin) stdin += chunk;
appendFileSync(` + "`" + calls + "`" + `, stdin + '\n');
const shot = join(mkdtempSync(join(dirname(` + "`" + image + "`" + `), 'tomako-browser-')), 'page.png');
copyFileSync(` + "`" + image + "`" + `, shot);
console.log(JSON.stringify({ok: true, text: 'shot', image: {path: shot, mime: 'image/png'}}));`
	s := browserToolSession(t, helper, browserRuntime())
	s.events = make(chan core.Event, 16)
	if shotsDir != "" {
		s.extraEnv = append(s.extraEnv, stepShotsDirEnv+"="+shotsDir)
	}
	t.Setenv(stepShotsDirEnv, "")
	return s, calls
}

func runChromeStep(t *testing.T, s *appServerSession, id string, args map[string]any) {
	t.Helper()
	s.handleItemStarted(map[string]any{"type": "dynamicToolCall", "id": id, "tool": browserToolName, "arguments": args})
	if _, running := nextActivity(t, s); running == nil || running.Surface != "chrome" {
		t.Fatalf("running=%+v", running)
	}
	s.surfaceSteps.storeResult(id, browserStepResult{path: browserPathChrome})
	s.handleItemCompleted(map[string]any{"type": "dynamicToolCall", "id": id, "tool": browserToolName, "status": "completed", "arguments": args, "contentItems": []any{}})
	if _, returned := nextActivity(t, s); returned == nil || returned.Status != "returned" || returned.Shot != "" {
		t.Fatalf("returned=%+v", returned)
	}
}

// nextChromeShot waits for the picture that follows a returned Chrome step.
func nextChromeShot(t *testing.T, s *appServerSession, dir, id string) *core.PublicActivity {
	t.Helper()
	event, update := nextActivity(t, s)
	if event.TraceID != id || update == nil || update.Status != "returned" || update.Shot == "" {
		t.Fatalf("picture of %s: event=%+v activity=%+v", id, event, update)
	}
	checkStoredShot(t, dir, update.Shot)
	return update
}

func TestEveryChromeStepGetsItsOwnPicture(t *testing.T) {
	dir := t.TempDir()
	s, calls := chromeShotSession(t, dir)
	runChromeStep(t, s, "c1", map[string]any{"action": "open", "path": "local-chrome", "taskName": "t", "title": "打开交易列表"})
	first := nextChromeShot(t, s, dir, "c1")
	runChromeStep(t, s, "c2", map[string]any{"action": "fill", "ref": "3", "text": "hi", "title": "填写筛选条件"})
	second := nextChromeShot(t, s, dir, "c2")
	if left, _ := filepath.Glob(filepath.Join(filepath.Dir(dir), "*", "tomako-browser-*")); len(left) != 0 {
		t.Fatalf("the helper's temporary screenshots are removed once copied: %v", left)
	}
	want := core.PublicActivity{Kind: "surface_step", Status: "returned", Title: "填写筛选条件", Action: "fill", Surface: "chrome", SurfaceKey: "chrome", Shot: second.Shot}
	if *second != want || first.Shot == second.Shot {
		t.Fatalf("first=%+v second=%+v", first, second)
	}
	data, _ := os.ReadFile(calls)
	if strings.Count(string(data), `"action":"screenshot"`) != 2 || strings.Count(string(data), "\n") != 2 {
		t.Fatalf("one helper screenshot per step, got %q", data)
	}
}

func TestLastChromePictureLandsBeforeTheTurnEnds(t *testing.T) {
	dir := t.TempDir()
	s, _ := chromeShotSession(t, dir)
	s.surfaceSteps.browserPath = browserPathChrome
	runChromeStep(t, s, "c1", map[string]any{"action": "click", "ref": "4"})
	s.endChromeCaptureForTurn(true)
	select {
	case event := <-s.events:
		if event.TraceID != "c1" || event.PublicActivity == nil || event.PublicActivity.Shot == "" {
			t.Fatalf("event=%+v", event)
		}
		checkStoredShot(t, dir, event.PublicActivity.Shot)
	default:
		t.Fatal("the last picture is reported before the turn's completion")
	}
}

func TestAFailedChromeStepHasNoPicture(t *testing.T) {
	s, calls := chromeShotSession(t, t.TempDir())
	s.surfaceSteps.browserPath = browserPathChrome
	item := map[string]any{"type": "dynamicToolCall", "id": "c1", "tool": browserToolName, "arguments": map[string]any{"action": "click", "ref": "4"}}
	s.handleItemStarted(item)
	item["status"] = "failed"
	s.handleItemCompleted(item)
	s.endChromeCaptureForTurn(true)
	if _, err := os.Stat(calls); err == nil {
		t.Fatal("a step that did not run leaves nothing new to picture")
	}
	if len(s.surfaceSteps.steps) != 0 {
		t.Fatalf("steps=%+v", s.surfaceSteps.steps)
	}
}

func TestChromePictureIsSkippedForCloudAgentsAndClosedPages(t *testing.T) {
	for name, setup := range map[string]struct {
		dir    bool
		action string
	}{"cloud agent": {false, "click"}, "closed page": {true, "close"}, "handed to the person": {true, "control"}} {
		t.Run(name, func(t *testing.T) {
			dir := ""
			if setup.dir {
				dir = t.TempDir()
			}
			s, calls := chromeShotSession(t, dir)
			s.surfaceSteps.browserPath = browserPathChrome
			runChromeStep(t, s, "c1", map[string]any{"action": setup.action})
			s.endChromeCaptureForTurn(true)
			select {
			case event := <-s.events:
				t.Fatalf("unexpected %+v", event)
			default:
			}
			if _, err := os.Stat(calls); err == nil {
				t.Fatal("the helper must not be asked for a screenshot")
			}
		})
	}
}

func TestModelChromeScreenshotIsKeptLocally(t *testing.T) {
	dir := t.TempDir()
	s, _ := chromeShotSession(t, dir)
	s.surfaceSteps.browserPath = browserPathChrome
	png := filepath.Join(t.TempDir(), "model.png")
	writeTestPNG(t, png, 1600, 2400)
	result := s.browserStepResult(map[string]any{"action": "screenshot"}, browserToolResult{ImagePath: png, ImageMime: "image/png", Shot: "0f8fad5b-d9cb-469f"})
	checkStoredShot(t, dir, result.shot)
	s.extraEnv = nil
	if got := s.browserStepResult(map[string]any{"action": "screenshot"}, browserToolResult{ImagePath: png, ImageMime: "image/png"}); got.shot != "" {
		t.Fatalf("a cloud Agent keeps nothing: %+v", got)
	}
}

func TestFirstBrowserStepWaitsToNameItsBrowser(t *testing.T) {
	s := surfaceTestSession(t)
	args := map[string]any{"action": "open", "url": "https://example.com", "title": "正在打开示例网站"}
	s.handleItemStarted(map[string]any{"type": "dynamicToolCall", "id": "c1", "tool": browserToolName, "arguments": args})
	if _, running := nextActivity(t, s); running != nil {
		t.Fatalf("a guessed browser was named: %+v", running)
	}
	s.surfaceSteps.storeResult("c1", s.browserStepResult(args, browserToolResult{Text: "用户本机 Chrome；新开了一个标签页", Provider: "local-chrome", URL: "https://example.com/"}))
	s.handleItemCompleted(map[string]any{"type": "dynamicToolCall", "id": "c1", "tool": browserToolName, "status": "completed", "arguments": args, "contentItems": []any{}})
	if _, returned := nextActivity(t, s); returned == nil || returned.Surface != "chrome" || returned.Title != "正在打开示例网站" || returned.URL != "https://example.com/" {
		t.Fatalf("returned=%+v", returned)
	}
	// Once known, the next step is shown while it runs.
	s.handleItemStarted(map[string]any{"type": "dynamicToolCall", "id": "c2", "tool": browserToolName, "arguments": map[string]any{"action": "click", "ref": "0"}})
	if _, running := nextActivity(t, s); running == nil || running.Surface != "chrome" || running.Status != "running" {
		t.Fatalf("running=%+v", running)
	}
}

func TestListingTabsIsNotAStep(t *testing.T) {
	s := &appServerSession{}
	for _, args := range []map[string]any{{"action": "tabs"}, {"action": "tabs", "path": "cloud"}, {"action": "status"}} {
		item := map[string]any{"tool": browserToolName, "arguments": args, "status": "completed"}
		if got := s.surfaceStepStarted("dynamicToolCall", "c1", item); got != nil {
			t.Fatalf("%v started a card: %+v", args, got)
		}
		if got := s.surfaceStepCompleted("dynamicToolCall", "c1", item); got != nil {
			t.Fatalf("%v finished a card: %+v", args, got)
		}
	}
	// Switching to a cloud tab does change the page.
	s.surfaceSteps.browserPath = browserPathCloud
	if got := s.surfaceStepStarted("dynamicToolCall", "c2", map[string]any{"tool": browserToolName, "arguments": map[string]any{"action": "tab", "tab": "t1"}}); got == nil || got.Action != "tab" {
		t.Fatalf("switching tabs should be a step: %+v", got)
	}
}

func TestAnOpenWithoutATitleIsNamedByItsTask(t *testing.T) {
	s := &appServerSession{}
	got := s.surfaceStepStarted("dynamicToolCall", "c1", map[string]any{"tool": browserToolName, "arguments": map[string]any{"action": "open", "path": "local-chrome", "taskName": "查看 ClickUp 定价页"}})
	if got == nil || got.Title != "查看 ClickUp 定价页" {
		t.Fatalf("got %+v", got)
	}
}

func TestAnOpenWithOnlyATitleNamesItsTaskByIt(t *testing.T) {
	raw, err := browserToolInput(map[string]any{"action": "open", "url": "https://clickup.com/pricing", "title": "打开定价页"})
	if err != nil || !strings.Contains(string(raw), `"taskName":"打开定价页"`) || strings.Contains(string(raw), `"title"`) {
		t.Fatalf("got %s, %v", raw, err)
	}
	raw, _ = browserToolInput(map[string]any{"action": "open", "taskName": "竞品调研", "title": "打开定价页"})
	if !strings.Contains(string(raw), `"taskName":"竞品调研"`) {
		t.Fatalf("got %s", raw)
	}
}
