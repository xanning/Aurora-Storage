package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/chromedp/cdproto/network"
	"github.com/chromedp/cdproto/page"
	"github.com/chromedp/chromedp"
)

const (
	photosHome  = "https://photos.google.com/"
	batchPath   = "/PhotosUi/data/batchexecute"
	stealthShim = "Object.defineProperty(navigator, 'webdriver', {get: () => undefined});"
)

var errNotLogged = errors.New("not logged in: the browser profile has no Google session, open /login on the service to sign in once")

var (
	fsidRe = regexp.MustCompile(`f\.sid=([^&]+)`)
	blRe   = regexp.MustCompile(`bl=([^&]+)`)
	atRe   = regexp.MustCompile(`(?:^|&)at=([^&]+)`)
)

type renewState struct {
	mu      sync.Mutex
	run     sync.Mutex
	lastOK  time.Time
	lastErr string
}

var (
	renewal    renewState
	needsLogin atomic.Bool
	loginDone  = make(chan struct{}, 1)
)

func (r *renewState) status() (time.Time, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.lastOK, r.lastErr
}

func (r *renewState) record(err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err == nil {
		r.lastOK, r.lastErr = time.Now(), ""
		return
	}
	r.lastErr = err.Error()
}

type capture struct {
	mu   sync.Mutex
	fsid string
	bl   string
	at   string
}

func (c *capture) complete() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.fsid != "" && c.bl != "" && c.at != ""
}

func (c *capture) feed(rawURL, body string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if m := fsidRe.FindStringSubmatch(rawURL); m != nil {
		c.fsid = m[1]
	}
	if m := blRe.FindStringSubmatch(rawURL); m != nil {
		c.bl = m[1]
	}
	if m := atRe.FindStringSubmatch(body); m != nil {
		if v, err := url.QueryUnescape(m[1]); err == nil {
			c.at = v
		}
	}
}

func findChrome() (string, error) {
	if p := conf.Renew.ChromePath; p != "" {
		if _, err := os.Stat(p); err != nil {
			return "", fmt.Errorf("renew.chrome_path %s: %w", p, err)
		}
		return p, nil
	}
	var names, paths []string
	switch runtime.GOOS {
	case "windows":
		for _, base := range []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)"), os.Getenv("LocalAppData")} {
			if base == "" {
				continue
			}
			paths = append(paths,
				filepath.Join(base, "Google", "Chrome", "Application", "chrome.exe"),
				filepath.Join(base, "Microsoft", "Edge", "Application", "msedge.exe"),
			)
		}
	case "darwin":
		paths = []string{"/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"}
	default:
		names = []string{"google-chrome", "google-chrome-stable", "chromium", "chromium-browser"}
	}
	for _, n := range names {
		if p, err := exec.LookPath(n); err == nil {
			return p, nil
		}
	}
	for _, p := range paths {
		if _, err := os.Stat(p); err == nil {
			return p, nil
		}
	}
	return "", errors.New("no chrome or chromium found, install one or set renew.chrome_path")
}

func startXvfb() (func(), error) {
	disp := conf.Renew.XvfbDisplay
	cmd := exec.Command(conf.Renew.XvfbPath, disp, "-screen", "0",
		fmt.Sprintf("%dx%dx24", conf.Renew.WindowWidth, conf.Renew.WindowHeight), "-nolisten", "tcp")
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("start %s: %w", conf.Renew.XvfbPath, err)
	}
	old, had := os.LookupEnv("DISPLAY")
	os.Setenv("DISPLAY", disp)
	time.Sleep(millis(conf.Renew.XvfbWaitMs))
	return func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		if had {
			os.Setenv("DISPLAY", old)
		} else {
			os.Unsetenv("DISPLAY")
		}
	}, nil
}

func onLoginPage(loc string) bool {
	return strings.Contains(loc, "accounts.google.com") || strings.Contains(loc, "ServiceLogin") || strings.Contains(loc, "signin")
}

func runFor(ctx context.Context, d time.Duration, actions ...chromedp.Action) error {
	c, cancel := context.WithTimeout(ctx, d)
	defer cancel()
	return chromedp.Run(c, actions...)
}

type browser struct {
	ctx  context.Context
	stop func()
}

func launchBrowser(parent context.Context, headless bool, budget time.Duration) (*browser, error) {
	exe, err := findChrome()
	if err != nil {
		return nil, err
	}
	rc := conf.Renew
	if err := os.MkdirAll(rc.ProfileDir, 0o755); err != nil {
		return nil, err
	}
	var stops []func()
	stopAll := func() {
		for i := len(stops) - 1; i >= 0; i-- {
			stops[i]()
		}
	}
	if !headless && runtime.GOOS == "linux" && os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == "" {
		if !rc.Xvfb {
			return nil, errors.New("no display available: enable renew.xvfb, set renew.headless, or run on a desktop session")
		}
		stop, err := startXvfb()
		if err != nil {
			return nil, err
		}
		stops = append(stops, stop)
	}

	opts := append([]chromedp.ExecAllocatorOption{}, chromedp.DefaultExecAllocatorOptions[:]...)
	opts = append(opts,
		chromedp.ExecPath(exe),
		chromedp.UserDataDir(rc.ProfileDir),
		chromedp.WindowSize(rc.WindowWidth, rc.WindowHeight),
		chromedp.Flag("headless", headless),
		chromedp.Flag("enable-automation", false),
		chromedp.Flag("no-sandbox", rc.NoSandbox),
		chromedp.Flag("disable-blink-features", "AutomationControlled"),
		chromedp.Flag("lang", rc.Locale),
	)

	tctx, cancelT := context.WithTimeout(parent, budget)
	stops = append(stops, cancelT)
	allocCtx, cancelA := chromedp.NewExecAllocator(tctx, opts...)
	stops = append(stops, cancelA)
	ctx, cancelC := chromedp.NewContext(allocCtx, chromedp.WithErrorf(func(format string, args ...any) {
		if strings.Contains(format, "unmarshal event") {
			return
		}
		logf(format, args...)
	}))
	stops = append(stops, cancelC)

	if err := chromedp.Run(ctx, network.Enable(), chromedp.ActionFunc(func(c context.Context) error {
		_, err := page.AddScriptToEvaluateOnNewDocument(stealthShim).Do(c)
		return err
	})); err != nil {
		stopAll()
		return nil, fmt.Errorf("start browser: %w", err)
	}
	return &browser{ctx: ctx, stop: stopAll}, nil
}

func watchCapture(ctx context.Context) *capture {
	cap := &capture{}
	chromedp.ListenTarget(ctx, func(ev any) {
		e, ok := ev.(*network.EventRequestWillBeSent)
		if !ok || e.Request == nil || e.Request.Method != "POST" || !strings.Contains(e.Request.URL, batchPath) {
			return
		}
		var body strings.Builder
		for _, p := range e.Request.PostDataEntries {
			if dec, err := base64.StdEncoding.DecodeString(p.Bytes); err == nil {
				body.Write(dec)
			} else {
				body.WriteString(p.Bytes)
			}
		}
		if body.Len() > 0 {
			cap.feed(e.Request.URL, body.String())
			return
		}
		reqID, reqURL := e.RequestID, e.Request.URL
		go func() {
			var data string
			err := chromedp.Run(ctx, chromedp.ActionFunc(func(c context.Context) error {
				d, err := network.GetRequestPostData(reqID).Do(c)
				data = d
				return err
			}))
			if err == nil {
				cap.feed(reqURL, data)
			}
		}()
	})
	return cap
}

func grabWebCreds(ctx context.Context, cap *capture) (*credsFile, error) {
	rc := conf.Renew
	if err := runFor(ctx, secs(rc.PageTimeoutSec), chromedp.Navigate(photosHome)); err != nil {
		return nil, fmt.Errorf("open photos: %w", err)
	}
	_ = chromedp.Run(ctx, chromedp.Sleep(millis(rc.SettleMs)))

	var loc string
	if err := chromedp.Run(ctx, chromedp.Location(&loc)); err != nil {
		return nil, err
	}
	cookies, err := getCookies(ctx, []string{photosHome})
	if err != nil {
		return nil, err
	}
	if onLoginPage(loc) || strings.Contains(loc, "/photos/about") || !hasGoogleSession(cookies) {
		return nil, errNotLogged
	}

	waitCapture := func(d time.Duration) {
		end := time.Now().Add(d)
		for time.Now().Before(end) && !cap.complete() {
			time.Sleep(500 * time.Millisecond)
		}
	}
	waitCapture(secs(rc.CaptureWaitSec))
	if !cap.complete() {
		logf("no batchexecute call observed yet, nudging the page")
		_ = chromedp.Run(ctx, chromedp.Evaluate("window.scrollBy(0, 800)", nil))
		waitCapture(secs(rc.NudgeWaitSec))
	}
	if !cap.complete() {
		return nil, errors.New("failed to capture session tokens from the photos page")
	}

	cookies, err = getCookies(ctx, []string{photosHome})
	if err != nil {
		return nil, err
	}
	parts := make([]string, 0, len(cookies))
	for _, ck := range cookies {
		parts = append(parts, ck.Name+"="+ck.Value)
	}
	cookieHeader := strings.Join(parts, "; ")
	var ua string
	if err := chromedp.Run(ctx, chromedp.Evaluate("navigator.userAgent", &ua)); err != nil {
		return nil, err
	}
	ua = strings.ReplaceAll(ua, "HeadlessChrome", "Chrome")
	cap.mu.Lock()
	defer cap.mu.Unlock()
	return &credsFile{Cookie: cookieHeader, At: cap.at, Fsid: cap.fsid, Bl: cap.bl, UA: ua}, nil
}

func captureBudget() time.Duration {
	rc := conf.Renew
	return secs(rc.PageTimeoutSec + rc.CaptureWaitSec + rc.NudgeWaitSec + 30)
}

func captureCreds(parent context.Context) (*credsFile, error) {
	b, err := launchBrowser(parent, conf.Renew.Headless, captureBudget())
	if err != nil {
		return nil, err
	}
	defer b.stop()
	return grabWebCreds(b.ctx, watchCapture(b.ctx))
}

func writeCreds(c *credsFile) error {
	data, err := json.Marshal(c)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(conf.Paths.Creds), 0o755); err != nil {
		return err
	}
	tmp := conf.Paths.Creds + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, conf.Paths.Creds)
}

func renewOnce(ctx context.Context) error {
	renewal.run.Lock()
	defer renewal.run.Unlock()
	c, err := captureCreds(ctx)
	if err == nil {
		err = writeCreds(c)
	}
	renewal.record(err)
	if errors.Is(err, errNotLogged) {
		needsLogin.Store(true)
	} else if err == nil {
		needsLogin.Store(false)
	}
	return err
}

func renewLoop(ctx context.Context) {
	interval := time.Duration(conf.Renew.IntervalMin) * time.Minute
	next := time.Duration(0)
	if st, err := os.Stat(conf.Paths.Creds); err == nil {
		if age := time.Since(st.ModTime()); age < interval {
			next = interval - age
		}
	}
	for {
		select {
		case <-ctx.Done():
			return
		case <-loginDone:
			next = interval
			continue
		case <-time.After(next):
		}
		err := renewOnce(ctx)
		switch {
		case err == nil:
			logf("session renewed")
			next = interval
		case errors.Is(err, errNotLogged):
			logf("session renew skipped: waiting for the one-time login at /login")
			next = interval
		default:
			logf("session renew failed: %v", err)
			next = secs(conf.Renew.RetrySec)
		}
	}
}
