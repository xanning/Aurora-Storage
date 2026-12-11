package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
)

var gotohpMu sync.Mutex

func gotohpAsset() (string, error) {
	switch runtime.GOOS + "/" + runtime.GOARCH {
	case "linux/amd64":
		return "gotohp-cli_amd64", nil
	case "windows/amd64":
		return "gotohp-cli-x64.exe", nil
	case "darwin/amd64", "darwin/arm64":
		return "gotohp-cli-macos-universal", nil
	}
	return "", fmt.Errorf("no gotohp-cli build for %s/%s, set paths.gotohp_cli to your own build", runtime.GOOS, runtime.GOARCH)
}

func getTo(ctx context.Context, rawURL string, w io.Writer) error {
	req, err := http.NewRequestWithContext(ctx, "GET", rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("User-Agent", conf.HTTP.UserAgent)
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("%s answered http %d", rawURL, resp.StatusCode)
	}
	_, err = io.Copy(w, resp.Body)
	return err
}

func expectedSum(sums, asset string) string {
	for _, line := range strings.Split(sums, "\n") {
		f := strings.Fields(line)
		if len(f) >= 2 && strings.TrimPrefix(f[len(f)-1], "*") == asset {
			return strings.ToLower(f[0])
		}
	}
	return ""
}

func ensureGotohp(ctx context.Context) error {
	gotohpMu.Lock()
	defer gotohpMu.Unlock()
	path := conf.Paths.GotohpCLI
	if st, err := os.Stat(path); err == nil && !st.IsDir() {
		return nil
	}
	if !conf.Gotohp.AutoDownload {
		return fmt.Errorf("gotohp-cli not found at %s and gotohp.auto_download is off", path)
	}
	asset, err := gotohpAsset()
	if err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(ctx, secs(conf.Gotohp.DownloadTimeoutSec))
	defer cancel()
	base := strings.TrimRight(conf.Gotohp.BaseURL, "/") + "/" + conf.Gotohp.Version + "/"
	logf("downloading gotohp-cli %s (%s)", conf.Gotohp.Version, asset)

	var sums strings.Builder
	if err := getTo(cctx, base+"SHA256SUMS.txt", &sums); err != nil {
		return fmt.Errorf("download checksums: %w", err)
	}
	want := expectedSum(sums.String(), asset)
	if want == "" {
		return fmt.Errorf("no checksum listed for %s", asset)
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".new"
	f, err := os.Create(tmp)
	if err != nil {
		return err
	}
	h := sha256.New()
	err = getTo(cctx, base+asset, io.MultiWriter(f, h))
	f.Close()
	if err != nil {
		os.Remove(tmp)
		return fmt.Errorf("download %s: %w", asset, err)
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		os.Remove(tmp)
		return errors.New("gotohp-cli checksum mismatch, refusing to install it")
	}
	if err := os.Chmod(tmp, 0o755); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		os.Remove(tmp)
		return err
	}
	logf("gotohp-cli installed at %s", path)
	return nil
}
