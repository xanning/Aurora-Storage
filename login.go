package main

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/chromedp/cdproto/input"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
)

//go:embed login.html
var loginHTML []byte

const (
	embeddedSetupURL = "https://accounts.google.com/EmbeddedSetup"
	webSignInURL     = "https://accounts.google.com/ServiceLogin?continue=https://photos.google.com/"
)

const dismissDialogJS = `(() => {
	const els = [...document.querySelectorAll('div[role=dialog] button, div[role=dialog] [role=button]')].filter(e => e.offsetParent !== null);
	if (!els.length) return "";
	const b = els[els.length - 1];
	const t = (b.innerText || "").trim();
	b.click();
	return t || "clicked";
})()`

type loginSession struct {
	token  string
	cancel context.CancelFunc
	mu     sync.Mutex
	ctx    context.Context
	subs   map[chan []byte]struct{}
	frame  []byte
	state  string
}

var currentLogin struct {
	mu  sync.Mutex
	cur *loginSession
}

func sse(event string, payload any) []byte {
	data, _ := json.Marshal(payload)
	return []byte("event: " + event + "\ndata: " + string(data) + "\n\n")
}

func (s *loginSession) broadcast(msg []byte, keep bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if keep {
		s.frame = msg
	}
	for ch := range s.subs {
		select {
		case ch <- msg:
		default:
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- msg:
			default:
			}
		}
	}
}

func (s *loginSession) setState(text string, done bool) {
	logf("login: %s", text)
	msg := sse("state", map[string]any{"text": text, "done": done})
	s.mu.Lock()
	s.state = string(msg)
	s.mu.Unlock()
	s.broadcast(msg, false)
}

func (s *loginSession) subscribe() (chan []byte, func()) {
	ch := make(chan []byte, 2)
	s.mu.Lock()
	s.subs[ch] = struct{}{}
	if s.state != "" {
		ch <- []byte(s.state)
	}
	if s.frame != nil {
		select {
		case ch <- s.frame:
		default:
		}
	}
	s.mu.Unlock()
	return ch, func() {
		s.mu.Lock()
		delete(s.subs, ch)
		s.mu.Unlock()
	}
}

func newToken() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func gotohpAdd(ctx context.Context, token string) error {
	if err := ensureGotohp(ctx); err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(conf.Paths.GotohpConfig), 0o755); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, conf.Paths.GotohpCLI, "--config", conf.Paths.GotohpConfig, "creds", "add", "-")
	cmd.Stdin = strings.NewReader(token)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("gotohp creds add failed: %v: %s", err, tail(string(out), 400))
	}
	return nil
}

func oauthCookie(ctx context.Context) string {
	cs, err := getCookies(ctx, []string{"https://accounts.google.com/"})
	if err != nil {
		return ""
	}
	for _, ck := range cs {
		if ck.Name == "oauth_token" {
			return ck.Value
		}
	}
	return ""
}

func (s *loginSession) startScreencast(ctx context.Context) error {
	chromedp.ListenTarget(ctx, func(ev any) {
		e, ok := ev.(*page.EventScreencastFrame)
		if !ok {
			return
		}
		sid := e.SessionID
		go func() {
			_ = chromedp.Run(ctx, chromedp.ActionFunc(func(c context.Context) error {
				return page.ScreencastFrameAck(sid).Do(c)
			}))
		}()
		w, h := conf.Renew.WindowWidth, conf.Renew.WindowHeight
		if e.Metadata != nil && e.Metadata.DeviceWidth > 0 {
			w, h = int(e.Metadata.DeviceWidth), int(e.Metadata.DeviceHeight)
		}
		s.broadcast(sse("frame", map[string]any{"w": w, "h": h, "d": e.Data}), true)
	})
	return chromedp.Run(ctx, chromedp.ActionFunc(func(c context.Context) error {
		return page.StartScreencast().
			WithFormat(page.ScreencastFormatJpeg).
			WithQuality(int64(conf.Login.FrameQuality)).
			WithMaxWidth(int64(conf.Renew.WindowWidth)).
			WithMaxHeight(int64(conf.Renew.WindowHeight)).
			WithEveryNthFrame(int64(conf.Login.EveryNthFrame)).
			Do(c)
	}))
}

func (s *loginSession) run(parent context.Context) error {
	budget := 2*time.Duration(conf.Renew.LoginTimeoutMin)*time.Minute + captureBudget()
	b, err := launchBrowser(parent, conf.Login.Headless, budget)
	if err != nil {
		return err
	}
	defer b.stop()
	ctx := b.ctx
	s.mu.Lock()
	s.ctx = ctx
	s.mu.Unlock()
	cap := watchCapture(ctx)
	if err := s.startScreencast(ctx); err != nil {
		return fmt.Errorf("start screencast: %w", err)
	}
	poll := func(what string, ready func() bool) error {
		deadline := time.Now().Add(time.Duration(conf.Renew.LoginTimeoutMin) * time.Minute)
		for !ready() {
			if time.Now().After(deadline) {
				return errors.New("login timed out waiting for " + what)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(millis(conf.Login.PollMs)):
			}
		}
		return nil
	}

	if st, err := os.Stat(conf.Paths.GotohpConfig); err == nil && st.Size() > 0 {
		logf("login: uploader account already linked, skipping step 1")
	} else {
		if err := runFor(ctx, secs(conf.Renew.PageTimeoutSec), chromedp.Navigate(embeddedSetupURL)); err != nil {
			return fmt.Errorf("open sign-in page: %w", err)
		}
		s.setState("Step 1 of 2: sign in to your Google account in the window below", false)
		var token string
		if err := poll("the uploader sign-in", func() bool {
			token = oauthCookie(ctx)
			return token != ""
		}); err != nil {
			return err
		}
		s.setState("Linking the uploader account", false)
		if err := gotohpAdd(ctx, token); err != nil {
			return err
		}
	}

	if err := runFor(ctx, secs(conf.Renew.PageTimeoutSec), chromedp.Navigate(webSignInURL)); err != nil {
		return fmt.Errorf("open web sign-in page: %w", err)
	}
	s.setState("Step 2 of 2: sign in once more so Google Photos on the web is connected", false)
	if err := poll("the Google Photos sign-in", func() bool {
		var loc string
		if chromedp.Run(ctx, chromedp.Location(&loc)) != nil {
			return false
		}
		if !strings.Contains(loc, "photos.google.com") || strings.Contains(loc, "/photos/about") {
			return false
		}
		cs, err := getCookies(ctx, []string{photosHome})
		return err == nil && hasGoogleSession(cs)
	}); err != nil {
		return err
	}

	s.setState("Preparing Google Photos", false)
	_ = chromedp.Run(ctx, chromedp.Sleep(millis(conf.Renew.SettleMs)))
	for i := 0; i < conf.Login.OnboardingSteps; i++ {
		var clicked string
		if err := chromedp.Run(ctx, chromedp.Evaluate(dismissDialogJS, &clicked)); err != nil || clicked == "" {
			break
		}
		logf("login: dismissed photos dialog %q", clicked)
		_ = chromedp.Run(ctx, chromedp.Sleep(millis(conf.Login.OnboardingWait)))
	}

	s.setState("Saving the Photos session", false)
	creds, err := grabWebCreds(ctx, cap)
	if err != nil {
		return err
	}
	if err := writeCreds(creds); err != nil {
		return err
	}
	renewal.record(nil)
	needsLogin.Store(false)
	s.setState("All set, the uploader is ready", true)
	time.Sleep(millis(conf.Login.CloseDelayMs))
	return nil
}

func (a *app) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(loginHTML)
}

func (a *app) handleLoginStart(w http.ResponseWriter, r *http.Request) {
	if err := a.checkPassword(r); err != nil {
		writeErr(w, err)
		return
	}
	currentLogin.mu.Lock()
	defer currentLogin.mu.Unlock()
	if currentLogin.cur != nil {
		writeErr(w, &httpError{409, "a login session is already open"})
		return
	}
	if !renewal.run.TryLock() {
		writeErr(w, &httpError{409, "a session refresh is running, try again in a minute"})
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &loginSession{token: newToken(), cancel: cancel, subs: map[chan []byte]struct{}{}}
	currentLogin.cur = s
	go func() {
		err := s.run(ctx)
		if err != nil {
			s.setState("Login failed: "+err.Error(), true)
			logf("login failed: %v", err)
		} else {
			select {
			case loginDone <- struct{}{}:
			default:
			}
		}
		cancel()
		renewal.run.Unlock()
		currentLogin.mu.Lock()
		currentLogin.cur = nil
		currentLogin.mu.Unlock()
	}()
	writeJSON(w, 200, map[string]string{"token": s.token})
}

func (a *app) sessionFor(r *http.Request) (*loginSession, error) {
	currentLogin.mu.Lock()
	s := currentLogin.cur
	currentLogin.mu.Unlock()
	t := r.URL.Query().Get("t")
	if s == nil || subtle.ConstantTimeCompare([]byte(t), []byte(s.token)) != 1 {
		return nil, &httpError{404, "no such login session"}
	}
	return s, nil
}

func (a *app) handleLoginStream(w http.ResponseWriter, r *http.Request) {
	s, err := a.sessionFor(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	fl, ok := w.(http.Flusher)
	if !ok {
		writeErr(w, &httpError{500, "streaming unsupported"})
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(200)
	fl.Flush()
	ch, unsub := s.subscribe()
	defer unsub()
	for {
		select {
		case <-r.Context().Done():
			return
		case msg := <-ch:
			if _, err := w.Write(msg); err != nil {
				return
			}
			fl.Flush()
		}
	}
}

type inputEvent struct {
	T    string  `json:"t"`
	A    string  `json:"a"`
	X    float64 `json:"x"`
	Y    float64 `json:"y"`
	B    int     `json:"b"`
	DX   float64 `json:"dx"`
	DY   float64 `json:"dy"`
	Mod  int64   `json:"mod"`
	CC   int64   `json:"cc"`
	Key  string  `json:"key"`
	Code string  `json:"code"`
	Text string  `json:"text"`
	KC   int64   `json:"kc"`
}

func mouseButton(b int) input.MouseButton {
	switch b {
	case 1:
		return input.Middle
	case 2:
		return input.Right
	}
	return input.Left
}

func (s *loginSession) dispatch(ev inputEvent) error {
	s.mu.Lock()
	ctx := s.ctx
	s.mu.Unlock()
	if ctx == nil {
		return nil
	}
	return chromedp.Run(ctx, chromedp.ActionFunc(func(c context.Context) error {
		switch ev.T {
		case "m":
			var p *input.DispatchMouseEventParams
			switch ev.A {
			case "down":
				p = input.DispatchMouseEvent(input.MousePressed, ev.X, ev.Y).WithButton(mouseButton(ev.B)).WithClickCount(max(ev.CC, 1))
			case "up":
				p = input.DispatchMouseEvent(input.MouseReleased, ev.X, ev.Y).WithButton(mouseButton(ev.B)).WithClickCount(max(ev.CC, 1))
			case "wheel":
				p = input.DispatchMouseEvent(input.MouseWheel, ev.X, ev.Y).WithDeltaX(ev.DX).WithDeltaY(ev.DY)
			default:
				p = input.DispatchMouseEvent(input.MouseMoved, ev.X, ev.Y)
			}
			return p.WithModifiers(input.Modifier(ev.Mod)).Do(c)
		case "k":
			typ := input.KeyUp
			if ev.A == "down" {
				typ = input.KeyRawDown
				if ev.Text != "" {
					typ = input.KeyDown
				}
			}
			p := input.DispatchKeyEvent(typ).
				WithModifiers(input.Modifier(ev.Mod)).
				WithKey(ev.Key).
				WithCode(ev.Code).
				WithWindowsVirtualKeyCode(ev.KC).
				WithNativeVirtualKeyCode(ev.KC)
			if ev.A == "down" && ev.Text != "" {
				p = p.WithText(ev.Text).WithUnmodifiedText(ev.Text)
			}
			return p.Do(c)
		case "s":
			return input.InsertText(ev.Text).Do(c)
		}
		return nil
	}))
}

func (a *app) handleLoginInput(w http.ResponseWriter, r *http.Request) {
	s, err := a.sessionFor(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	var body struct {
		Events []inputEvent `json:"events"`
	}
	if err := json.NewDecoder(io.LimitReader(r.Body, int64(conf.Login.MaxInputKB)<<10)).Decode(&body); err != nil {
		writeErr(w, &httpError{400, "invalid input"})
		return
	}
	for _, ev := range body.Events {
		if err := s.dispatch(ev); err != nil {
			break
		}
	}
	w.WriteHeader(204)
}

func (a *app) handleLoginStop(w http.ResponseWriter, r *http.Request) {
	s, err := a.sessionFor(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	s.cancel()
	w.WriteHeader(204)
}
