package main

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

type httpError struct {
	code   int
	detail string
}

func (e *httpError) Error() string { return e.detail }

type app struct {
	jobs    *store
	slots   chan struct{}
	jobsDir string
	outDir  string
}

var (
	jobIDRe   = regexp.MustCompile(`^[0-9a-f]{16}$`)
	badNameRe = regexp.MustCompile(`[^A-Za-z0-9._ -]`)
)

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, e error) {
	var he *httpError
	if errors.As(e, &he) {
		writeJSON(w, he.code, map[string]string{"detail": he.detail})
		return
	}
	writeJSON(w, 500, map[string]string{"detail": e.Error()})
}

func (a *app) checkPassword(r *http.Request) error {
	given := r.Header.Get("X-Upload-Password")
	if subtle.ConstantTimeCompare([]byte(given), []byte(conf.Password)) != 1 {
		time.Sleep(millis(conf.Limits.AuthFailDelayMs))
		return &httpError{401, "wrong password"}
	}
	return nil
}

func minFreeBytes() int64 {
	return int64(conf.Limits.MinFreeGB) << 30
}

func (a *app) free() int64 {
	return freeBytes(conf.BaseDir)
}

func (a *app) requireSpace(incoming int64) error {
	if a.free()-incoming < minFreeBytes() {
		return &httpError{507, "uploads are closed right now, the server is low on storage"}
	}
	return nil
}

func (a *app) credsReady() (bool, string) {
	_, lastErr := renewal.status()
	why := func(msg string) string {
		if lastErr != "" {
			return msg + " (last renew error: " + lastErr + ")"
		}
		return msg
	}
	st, err := os.Stat(conf.Paths.Creds)
	if err != nil {
		return false, why("no session yet - renewer has not produced creds.json")
	}
	age := time.Since(st.ModTime())
	if age > time.Duration(conf.Limits.CredsMaxAgeMin)*time.Minute {
		return false, why(fmt.Sprintf("session is stale (%.0f min old)", age.Minutes()))
	}
	return true, ""
}

func cleanHeader(v string) (string, error) {
	v = strings.TrimSpace(v)
	if v == "" {
		return "", nil
	}
	if len(v) > conf.Limits.MaxHeaderLen || strings.ContainsAny(v, "\r\n") {
		return "", &httpError{400, "bad header value"}
	}
	if !strings.HasPrefix(v, "http://") && !strings.HasPrefix(v, "https://") {
		return "", &httpError{400, "referer/origin must be a full http(s) url"}
	}
	return v, nil
}

type sourceReq struct {
	URL     string `json:"url"`
	Referer string `json:"referer"`
	Origin  string `json:"origin"`
}

func (s sourceReq) headers() (map[string]string, error) {
	out := map[string]string{}
	ref, err := cleanHeader(s.Referer)
	if err != nil {
		return nil, err
	}
	ori, err := cleanHeader(s.Origin)
	if err != nil {
		return nil, err
	}
	if ref != "" {
		out["Referer"] = ref
	}
	if ori != "" {
		u, err := url.Parse(ori)
		if err != nil || u.Host == "" {
			return nil, &httpError{400, "bad origin"}
		}
		out["Origin"] = u.Scheme + "://" + u.Host
	}
	return out, nil
}

func safeName(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	name = path.Base(name)
	if name == "." || name == "/" || name == "" {
		name = "video.bin"
	}
	name = badNameRe.ReplaceAllString(name, "_")
	if len(name) > conf.Limits.MaxNameLen {
		name = name[:conf.Limits.MaxNameLen]
	}
	if name == "" {
		return "video.bin"
	}
	return name
}

func (a *app) cleanupJobDir(id string) {
	_ = os.RemoveAll(filepath.Join(a.jobsDir, id))
}

func (a *app) acquire(ctx context.Context) error {
	select {
	case a.slots <- struct{}{}:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (a *app) release() {
	<-a.slots
}

func (a *app) transfer(ctx context.Context, id, src string, prep float64) error {
	if ok, why := a.credsReady(); !ok {
		return errors.New(why)
	}
	a.jobs.update(id, false, func(j *Job) {
		j.Status, j.Stage = "running", "plan"
		j.Parts.Prep = prep
	})
	ev := events{
		logf:     func(m string) { logf("job %s: %s", id, m); a.jobs.addLog(id, m) },
		progress: func(phase string, done, total int) { a.jobs.setPhase(id, phase, done, total) },
	}
	work := filepath.Join(a.jobsDir, id, "work")
	out := filepath.Join(a.outDir, id)
	_, err := mirrorSource(ctx, src, work, out, conf.Transfer.AlbumPrefix+id, ev)
	return err
}

func (a *app) fail(id string, err error) {
	logf("job %s failed: %v", id, err)
	a.jobs.finishFail(id, err)
	_ = os.RemoveAll(filepath.Join(a.outDir, id))
}

func (a *app) runMirror(id, src string, hdrs map[string]string) {
	defer a.cleanupJobDir(id)
	ctx := withExtraHeaders(context.Background(), hdrs)
	if err := a.acquire(ctx); err != nil {
		a.fail(id, err)
		return
	}
	defer a.release()
	if err := a.requireSpace(0); err != nil {
		a.fail(id, err)
		return
	}
	if err := a.transfer(ctx, id, src, 0.5); err != nil {
		a.fail(id, err)
		return
	}
	a.jobs.finishOK(id)
}

func (a *app) runFile(id, localPath string) {
	defer a.cleanupJobDir(id)
	ctx := context.Background()
	a.jobs.update(id, false, func(j *Job) { j.Stage, j.Status = "queued", "queued" })
	if err := a.acquire(ctx); err != nil {
		a.fail(id, err)
		return
	}
	defer a.release()
	if err := a.requireSpace(0); err != nil {
		a.fail(id, err)
		return
	}
	if ok, why := a.credsReady(); !ok {
		a.fail(id, errors.New(why))
		return
	}
	hlsDir := filepath.Join(a.jobsDir, id, "hls")
	a.jobs.update(id, true, func(j *Job) {
		j.Status, j.Stage = "running", "repackage"
		j.Parts.Fetch = 1
	})
	a.jobs.addLog(id, "repackaging source into fragmented-MP4 HLS")
	master, err := remuxToHLS(ctx, localPath, hlsDir, func(m string) { a.jobs.addLog(id, m) })
	if err != nil {
		a.fail(id, err)
		return
	}
	_ = os.Remove(localPath)
	if err := a.transfer(ctx, id, "file://"+filepath.ToSlash(master), 1); err != nil {
		a.fail(id, err)
		return
	}
	a.jobs.finishOK(id)
}

func (a *app) runLink(id, rawURL string, hdrs map[string]string) {
	dir := filepath.Join(a.jobsDir, id)
	ctx := withExtraHeaders(context.Background(), hdrs)
	localPath, err := a.fetchLink(ctx, id, dir, rawURL, hdrs)
	if err != nil {
		a.fail(id, err)
		a.cleanupJobDir(id)
		return
	}
	a.runFile(id, localPath)
}

func (a *app) fetchLink(ctx context.Context, id, dir, rawURL string, hdrs map[string]string) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	a.jobs.update(id, true, func(j *Job) { j.Status, j.Stage = "running", "fetch" })
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	name := safeName(u.Path)
	local := filepath.Join(dir, name)
	req, err := http.NewRequestWithContext(ctx, "GET", rawURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", conf.HTTP.UserAgent)
	for k, v := range hdrs {
		req.Header.Set(k, v)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("source answered http %d", resp.StatusCode)
	}
	mult := int64(conf.Limits.SpaceReserveMult)
	checkStep := int64(conf.Limits.SpaceCheckMB) << 20
	total := resp.ContentLength
	if total < 0 {
		total = 0
	}
	if total > 0 {
		if err := a.requireSpace(total * mult); err != nil {
			return "", err
		}
	}
	a.jobs.update(id, false, func(j *Job) { j.BytesTotal, j.Name = total, name })
	f, err := os.Create(local)
	if err != nil {
		return "", err
	}
	defer f.Close()
	buf := make([]byte, 1<<20)
	var done, lastCheck int64
	lastPush := time.Now()
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if _, err := f.Write(buf[:n]); err != nil {
				return "", err
			}
			done += int64(n)
			if done-lastCheck >= checkStep {
				lastCheck = done
				remaining := int64(0)
				if total > 0 {
					remaining = total*mult - done
				}
				if err := a.requireSpace(remaining); err != nil {
					return "", err
				}
			}
			if time.Since(lastPush) > 700*time.Millisecond {
				lastPush = time.Now()
				frac := 0.5
				if total > 0 {
					frac = float64(done) / float64(total)
				}
				d := done
				a.jobs.update(id, false, func(j *Job) { j.BytesDone = d; j.Parts.Fetch = frac })
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return "", rerr
		}
	}
	d := done
	a.jobs.update(id, true, func(j *Job) { j.BytesDone = d; j.Parts.Fetch = 1 })
	a.jobs.addLog(id, "download complete")
	return local, nil
}

func (a *app) handleStatus(w http.ResponseWriter, r *http.Request) {
	ok, why := a.credsReady()
	free := a.free()
	_, uploaderErr := os.Stat(conf.Paths.GotohpConfig)
	login := needsLogin.Load() || uploaderErr != nil
	writeJSON(w, 200, map[string]any{
		"needs_login": login, "login_url": "/login",
		"session_ok": ok, "detail": why, "accepting": free >= minFreeBytes(),
		"free_gb": float64(int(float64(free)/(1<<30)*10)) / 10, "min_free_gb": conf.Limits.MinFreeGB,
	})
}

func (a *app) handleAuth(w http.ResponseWriter, r *http.Request) {
	if err := a.checkPassword(r); err != nil {
		writeErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]bool{"ok": true})
}

func (a *app) decodeSource(r *http.Request) (sourceReq, map[string]string, error) {
	var req sourceReq
	if err := json.NewDecoder(io.LimitReader(r.Body, int64(conf.Limits.MaxBodyKB)<<10)).Decode(&req); err != nil {
		return req, nil, &httpError{400, "invalid request body"}
	}
	req.URL = strings.TrimSpace(req.URL)
	if !strings.HasPrefix(req.URL, "http://") && !strings.HasPrefix(req.URL, "https://") {
		return req, nil, &httpError{400, "give a valid http(s) url"}
	}
	hdrs, err := req.headers()
	return req, hdrs, err
}

func (a *app) handleMirror(w http.ResponseWriter, r *http.Request) {
	if err := a.checkPassword(r); err != nil {
		writeErr(w, err)
		return
	}
	if err := a.requireSpace(0); err != nil {
		writeErr(w, err)
		return
	}
	req, hdrs, err := a.decodeSource(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	name := req.URL
	if u, err := url.Parse(req.URL); err == nil {
		name = u.Host
	}
	id := a.jobs.create("mirror", name)
	go a.runMirror(id, req.URL, hdrs)
	writeJSON(w, 200, map[string]string{"job": id})
}

func (a *app) handleLink(w http.ResponseWriter, r *http.Request) {
	if err := a.checkPassword(r); err != nil {
		writeErr(w, err)
		return
	}
	if err := a.requireSpace(0); err != nil {
		writeErr(w, err)
		return
	}
	req, hdrs, err := a.decodeSource(r)
	if err != nil {
		writeErr(w, err)
		return
	}
	name := "video"
	if u, err := url.Parse(req.URL); err == nil {
		name = safeName(u.Path)
	}
	id := a.jobs.create("link", name)
	go a.runLink(id, req.URL, hdrs)
	writeJSON(w, 200, map[string]string{"job": id})
}

func (a *app) handleUpload(w http.ResponseWriter, r *http.Request) {
	if err := a.checkPassword(r); err != nil {
		writeErr(w, err)
		return
	}
	declared := r.ContentLength
	if declared < 0 {
		declared = 0
	}
	mult := int64(conf.Limits.SpaceReserveMult)
	checkStep := int64(conf.Limits.SpaceCheckMB) << 20
	if err := a.requireSpace(declared * mult); err != nil {
		writeErr(w, err)
		return
	}
	name := safeName(r.URL.Query().Get("name"))
	id := a.jobs.create("upload", name)
	dir := filepath.Join(a.jobsDir, id)
	abort := func(err error) {
		a.cleanupJobDir(id)
		a.jobs.remove(id)
		writeErr(w, err)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		abort(err)
		return
	}
	local := filepath.Join(dir, name)
	f, err := os.Create(local)
	if err != nil {
		abort(err)
		return
	}
	a.jobs.update(id, false, func(j *Job) {
		j.Status, j.Stage, j.BytesTotal = "running", "receiving", declared
	})
	buf := make([]byte, 1<<20)
	var got, since int64
	for {
		n, rerr := r.Body.Read(buf)
		if n > 0 {
			if _, err := f.Write(buf[:n]); err != nil {
				f.Close()
				abort(err)
				return
			}
			got += int64(n)
			since += int64(n)
			if since >= checkStep {
				since = 0
				remaining := declared - got
				if remaining < 0 {
					remaining = 0
				}
				if err := a.requireSpace(remaining * mult); err != nil {
					f.Close()
					abort(err)
					return
				}
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			f.Close()
			abort(&httpError{499, "upload interrupted"})
			return
		}
	}
	f.Close()
	if got == 0 {
		abort(&httpError{400, "empty upload"})
		return
	}
	g := got
	a.jobs.update(id, true, func(j *Job) { j.BytesDone = g })
	go a.runFile(id, local)
	writeJSON(w, 200, map[string]string{"job": id})
}

func (a *app) handleJob(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !jobIDRe.MatchString(id) {
		writeErr(w, &httpError{404, "unknown job"})
		return
	}
	j, ok := a.jobs.snapshot(id)
	if !ok {
		writeErr(w, &httpError{404, "unknown job"})
		return
	}
	writeJSON(w, 200, j)
}
