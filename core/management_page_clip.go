package core

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"image/jpeg"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// A fixed, read-only operation. Neither scripts, headers, cookies nor output paths
// are supplied by the caller. The worker uses the deployed visual browser.
//
//go:embed page_clip.mjs
var pageClipProgram string
var pageClipSlots = make(chan struct{}, 2)

type pageClipRequest struct {
	URL   string   `json:"url"`
	Quote string   `json:"quote"`
	Mode  string   `json:"mode,omitempty"`
	Marks []string `json:"marks,omitempty"`
}

func (p pageClipRequest) valid() bool {
	u, err := url.Parse(p.URL)
	switch p.Mode {
	case "overview":
		if p.Quote != "" || len(p.Marks) != 0 {
			return false
		}
	case "", "focus", "mark", "crop":
		if len(strings.TrimSpace(p.Quote)) < 12 || len(p.Quote) > 8000 || len(p.Marks) > 2 || (len(p.Marks) > 0 && p.Mode != "mark" && p.Mode != "crop") {
			return false
		}
		for _, mark := range p.Marks {
			if len(strings.TrimSpace(mark)) < 12 || len(mark) > 2000 {
				return false
			}
		}
	default:
		return false
	}
	return err == nil && u.Hostname() != "" && len(p.URL) <= 2048 && u.Scheme == "https" && u.User == nil && u.Port() == "" && u.RawQuery == "" && u.Fragment == "" && strings.Contains(u.Hostname(), ".")
}

func (m *ManagementServer) handlePageClip(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	// Management can run without auth for a developer's local UI. Never allow
	// anonymous captures or query credentials, even under that configuration.
	if m.token == "" || !strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") || !m.authenticate(r) {
		w.WriteHeader(401)
		return
	}
	dir := os.Getenv("SKILLS_OL_DIR")
	if !filepath.IsAbs(dir) {
		w.WriteHeader(503)
		return
	}
	var req pageClipRequest
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 20000))
	d.DisallowUnknownFields()
	if d.Decode(&req) != nil || d.Decode(new(any)) != io.EOF || !req.valid() {
		w.WriteHeader(400)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 55*time.Second)
	defer cancel()
	select {
	case pageClipSlots <- struct{}{}:
		defer func() { <-pageClipSlots }()
	case <-ctx.Done():
		w.WriteHeader(504)
		return
	}
	input, _ := json.Marshal(req)
	cmd := exec.CommandContext(ctx, "node", "--input-type=module", "-e", pageClipProgram)
	cmd.Dir = dir
	cmd.Env = []string{}
	for _, k := range []string{"PATH", "LANG", "LC_ALL", "HOME", "TZ", "PLAYWRIGHT_BROWSERS_PATH"} {
		if value, ok := os.LookupEnv(k); ok {
			cmd.Env = append(cmd.Env, k+"="+value)
		}
	}
	cmd.Stdin = bytes.NewReader(input)
	cmd.WaitDelay = 2 * time.Second
	data, err := cmd.Output()
	if err != nil {
		var exit *exec.ExitError
		if errors.As(err, &exit) && exit.ExitCode() == 3 {
			w.WriteHeader(204)
			return
		}
		if ctx.Err() != nil {
			w.WriteHeader(504)
			return
		}
		if errors.As(err, &exit) && exit.ExitCode() == 4 {
			w.WriteHeader(424)
			return
		}
		w.WriteHeader(502)
		return
	}
	img, err := jpeg.DecodeConfig(bytes.NewReader(data))
	retinaViewport := img.Width <= 2560 && img.Height <= 1680 && (req.Mode == "crop" || (img.Width == 2560 && img.Height == 1680))
	if err != nil || len(data) > 1500000 || img.Width < 80 || img.Height < 12 ||
		(!retinaViewport && (img.Width > 2000 || img.Height > 900)) {
		w.WriteHeader(502)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(data)
}
