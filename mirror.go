package main

import (
	"context"
	"crypto/sha1"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type events struct {
	logf     func(string)
	progress func(phase string, done, total int)
}

func readPiece(ctx context.Context, uri string, a, b int64) ([]byte, error) {
	out := make([]byte, 0, b-a)
	pos := a
	step := int64(conf.Transfer.ReadStepMB) << 20
	for pos < b {
		end := pos + step
		if end > b {
			end = b
		}
		part, err := rangeRead(ctx, uri, pos, end)
		if err != nil {
			return nil, err
		}
		out = append(out, part...)
		pos = end
	}
	return out, nil
}

func downloadSlab(ctx context.Context, c *chunk, path string, cover []byte) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	defer f.Close()
	if _, err := f.Write(cover); err != nil {
		return err
	}
	c.initLen = 0
	if c.init != nil {
		raw, err := rangeRead(ctx, c.init.uri, c.init.a, c.init.b)
		if err != nil {
			return err
		}
		if c.enc != nil && len(raw) >= 8 {
			tag := string(raw[4:8])
			if tag != "ftyp" && tag != "styp" && tag != "moov" {
				raw, err = decryptCBC(raw, c.enc.key, c.enc.iv0)
				if err != nil {
					return err
				}
			}
		}
		if _, err := f.Write(raw); err != nil {
			return err
		}
		c.initLen = int64(len(raw))
	}
	pcs := c.pieces
	if len(pcs) == 0 {
		pcs = []piece{{uri: c.uri, a: c.ca, b: c.cb}}
	}
	type result struct {
		data []byte
		err  error
	}
	results := make([]chan result, len(pcs))
	sem := make(chan struct{}, conf.Transfer.PieceWorkers)
	pctx, cancel := context.WithCancel(ctx)
	defer cancel()
	for i := range pcs {
		results[i] = make(chan result, 1)
		go func(i int) {
			sem <- struct{}{}
			defer func() { <-sem }()
			if pctx.Err() != nil {
				results[i] <- result{err: pctx.Err()}
				return
			}
			p := pcs[i]
			data, err := readPiece(pctx, p.uri, p.a, p.b)
			if err == nil && c.enc != nil {
				data, err = decryptCBC(data, c.enc.key, p.iv)
			}
			results[i] <- result{data, err}
		}(i)
	}
	c.plain = c.plain[:0]
	for i := range pcs {
		r := <-results[i]
		if r.err != nil {
			cancel()
			return r.err
		}
		if _, err := f.Write(r.data); err != nil {
			cancel()
			return err
		}
		c.plain = append(c.plain, int64(len(r.data)))
	}
	return nil
}

type gotohpOut struct {
	Results []struct {
		Path     string `json:"path"`
		Success  bool   `json:"success"`
		MediaKey string `json:"mediaKey"`
		Error    string `json:"error"`
	} `json:"results"`
}

func runGotohp(ctx context.Context, paths []string) (*gotohpOut, error) {
	return retry(ctx, conf.HTTP.GotohpRetries, fmt.Sprintf("gotohp batch of %d", len(paths)), func() (*gotohpOut, error) {
		args := append([]string{"--config", conf.Paths.GotohpConfig, "upload"}, paths...)
		args = append(args, "--no-tui", "--threads", fmt.Sprint(conf.Transfer.GotohpThreads), "--force")
		if conf.Gotohp.UseQuota {
			args = append(args, "--use-quota")
		}
		if conf.Gotohp.Saver {
			args = append(args, "--saver")
		}
		cmd := exec.CommandContext(ctx, conf.Paths.GotohpCLI, args...)
		var stdout, stderr strings.Builder
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		_ = cmd.Run()
		out := stdout.String()
		i := strings.Index(out, "{")
		if i < 0 {
			msg := stderr.String()
			if msg == "" {
				msg = out
			}
			return nil, errors.New("gotohp no json: " + tail(msg, 500))
		}
		var parsed gotohpOut
		if err := json.Unmarshal([]byte(out[i:]), &parsed); err != nil {
			return nil, err
		}
		return &parsed, nil
	})
}

func tail(s string, n int) string {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

func localizeKeyLine(ctx context.Context, line, base, outDir string) (string, error) {
	var ferr error
	res := uriRe.ReplaceAllStringFunc(line, func(m string) string {
		sub := uriRe.FindStringSubmatch(m)
		kb, err := fetchBytes(ctx, resolveURL(base, sub[1]))
		if err != nil {
			ferr = err
			return m
		}
		sum := sha1.Sum(kb)
		name := "key_" + hex.EncodeToString(sum[:])[:12] + ".key"
		if err := os.WriteFile(filepath.Join(outDir, name), kb, 0o644); err != nil {
			ferr = err
			return m
		}
		return `URI="` + name + `"`
	})
	return res, ferr
}

func mirrorSource(ctx context.Context, src, workDir, outDir, albumName string, ev events) (string, error) {
	chunkBytes := int64(conf.Transfer.ChunkMB) << 20
	if err := os.MkdirAll(workDir, 0o755); err != nil {
		return "", err
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return "", err
	}
	cover := makeCover()
	cl := int64(len(cover))
	ph, err := loadPhotos(conf.Paths.Creds)
	if err != nil {
		return "", err
	}

	masterText, err := fetchText(ctx, src)
	if err != nil {
		return "", err
	}
	mlines, refs := discoverTracks(masterText)
	if len(refs) == 0 {
		return "", errors.New("no renditions found in source playlist")
	}

	var plan []*track
	var jobs []*chunk
	for _, ref := range refs {
		full := resolveURL(src, ref.uri)
		text, err := fetchText(ctx, full)
		if err != nil {
			return "", err
		}
		head, segs, tailLines, err := parseMedia(ctx, text, full)
		if err != nil {
			return "", err
		}
		if len(segs) == 0 {
			return "", fmt.Errorf("track %s has no segments", ref.name)
		}
		var enc *encInfo
		for _, h := range head {
			if strings.HasPrefix(h, "#EXT-X-KEY") && strings.Contains(h, "METHOD=AES-128") {
				m := uriRe.FindStringSubmatch(h)
				if m == nil {
					return "", errors.New("AES-128 key line has no URI")
				}
				kb, err := fetchBytes(ctx, resolveURL(full, m[1]))
				if err != nil {
					return "", err
				}
				enc = &encInfo{key: kb}
				if iv := ivRe.FindStringSubmatch(h); iv != nil {
					enc.iv = parseHexIV(iv[1])
				}
				if sq := mediaSeqRe.FindStringSubmatch(text); sq != nil {
					fmt.Sscan(sq[1], &enc.seq)
				}
				break
			}
		}
		var newHead []string
		for _, h := range head {
			if strings.HasPrefix(h, "#EXT-X-KEY") {
				if enc != nil {
					continue
				}
				h, err = localizeKeyLine(ctx, h, full, outDir)
				if err != nil {
					return "", err
				}
			}
			newHead = append(newHead, h)
		}
		head = newHead

		var chunks []*chunk
		switch {
		case enc != nil:
			enc.iv0 = enc.ivAt(0)
			chunks = packSegments(segs, chunkBytes, enc.ivAt)
		case discreteSegments(segs):
			chunks = packSegments(segs, chunkBytes, nil)
		default:
			chunks = buildChunks(segs, chunkBytes)
		}
		ev.logf(describe(ref.name, segs, chunks))

		segURIs := map[string]bool{}
		for _, s := range segs {
			segURIs[s.uri] = true
		}
		t := &track{lineIdx: ref.lineIdx, name: ref.name, head: head, tail: tailLines, enc: enc != nil}
		mp0 := segs[0].mp
		for ci, c := range chunks {
			c.file = fmt.Sprintf("%s_%03d.png", ref.name, ci)
			c.path = filepath.Join(workDir, c.file)
			c.enc = enc
			if ci == 0 && mp0 != nil && (enc != nil || !segURIs[mp0.uri]) {
				c.init = &initRef{uri: mp0.uri, a: mp0.off, b: mp0.off + mp0.length}
				c.shift = mp0.length
			}
			t.chunks = append(t.chunks, c)
			jobs = append(jobs, c)
		}
		plan = append(plan, t)
	}

	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var firstErr error
	var errOnce sync.Once
	fail := func(e error) {
		errOnce.Do(func() {
			firstErr = e
			cancel()
		})
	}

	total := len(jobs)
	var progMu sync.Mutex
	dlDone, upDone := 0, 0
	ev.progress("download", 0, total)

	queue := make(chan *chunk, conf.Transfer.UploadQueue)
	var upWG sync.WaitGroup
	tUp := time.Now()

	uploader := func() {
		defer upWG.Done()
		for {
			var batch []*chunk
			select {
			case c, ok := <-queue:
				if !ok {
					return
				}
				batch = append(batch, c)
			case <-runCtx.Done():
				return
			}
			closed := false
			for len(batch) < conf.Transfer.UploadBatch && !closed {
				select {
				case c, ok := <-queue:
					if !ok {
						closed = true
					} else {
						batch = append(batch, c)
					}
				case <-time.After(millis(conf.Transfer.UploadLingerMs)):
					closed = true
				case <-runCtx.Done():
					return
				}
			}
			todo := batch
			var lastErr string
			for attempt := 0; attempt < conf.Transfer.UploadAttempts && len(todo) > 0; attempt++ {
				paths := make([]string, len(todo))
				for i, c := range todo {
					paths[i] = c.path
				}
				res, err := runGotohp(runCtx, paths)
				if err != nil {
					fail(err)
					return
				}
				byPath := map[string]int{}
				for i, r := range res.Results {
					byPath[r.Path] = i
				}
				var next []*chunk
				for _, c := range todo {
					i, ok := byPath[c.path]
					if ok && res.Results[i].Success && res.Results[i].MediaKey != "" {
						c.mediaKey = res.Results[i].MediaKey
						os.Remove(c.path)
					} else {
						if ok {
							lastErr = res.Results[i].Error
						}
						next = append(next, c)
					}
				}
				todo = next
				if len(todo) > 0 {
					ev.logf(fmt.Sprintf("retrying %d failed upload(s), attempt %d", len(todo), attempt+1))
					select {
					case <-runCtx.Done():
						return
					case <-time.After(secs(conf.Transfer.UploadRetryBase + attempt*conf.Transfer.UploadRetryStep)):
					}
				}
			}
			if len(todo) > 0 {
				fail(fmt.Errorf("gotohp upload failed for %s: %s", todo[0].file, lastErr))
				return
			}
			progMu.Lock()
			upDone += len(batch)
			d := upDone
			progMu.Unlock()
			ev.progress("upload", d, total)
		}
	}
	for i := 0; i < conf.Transfer.UploadProcs; i++ {
		upWG.Add(1)
		go uploader()
	}

	var dlWG sync.WaitGroup
	jobCh := make(chan *chunk)
	for i := 0; i < conf.Transfer.DownloadWorkers; i++ {
		dlWG.Add(1)
		go func() {
			defer dlWG.Done()
			for c := range jobCh {
				if runCtx.Err() != nil {
					continue
				}
				t0 := time.Now()
				if err := downloadSlab(runCtx, c, c.path, cover); err != nil {
					fail(err)
					continue
				}
				st, err := os.Stat(c.path)
				if err != nil {
					fail(err)
					continue
				}
				c.size = st.Size()
				progMu.Lock()
				dlDone++
				d := dlDone
				progMu.Unlock()
				ev.logf(fmt.Sprintf("prepared %s %.1fMB in %.0fs", c.file, float64(c.size)/1e6, time.Since(t0).Seconds()))
				ev.progress("download", d, total)
				select {
				case queue <- c:
				case <-runCtx.Done():
				}
			}
		}()
	}
	for _, c := range jobs {
		select {
		case jobCh <- c:
		case <-runCtx.Done():
		}
	}
	close(jobCh)
	dlWG.Wait()
	close(queue)
	upWG.Wait()

	cleanup := func() {
		for _, c := range jobs {
			os.Remove(c.path)
		}
	}
	if firstErr != nil {
		cleanup()
		return "", firstErr
	}
	if err := ctx.Err(); err != nil {
		cleanup()
		return "", err
	}
	for _, c := range jobs {
		if c.mediaKey == "" {
			return "", fmt.Errorf("missing upload key for %s", c.file)
		}
	}
	ev.progress("upload", total, total)
	ev.logf(fmt.Sprintf("uploaded %d file(s) in %.0fs", total, time.Since(tUp).Seconds()))

	ev.progress("album", 0, 1)
	var allKeys []any
	for _, t := range plan {
		for _, c := range t.chunks {
			allKeys = append(allKeys, c.mediaKey)
		}
	}
	res, err := ph.rpc(ctx, []rpcCall{{"OXvT9d", []any{albumName, nil, 2}}})
	if err != nil {
		return "", err
	}
	album := str(idx(res["OXvT9d"], 0, 0))
	if album == "" {
		return "", errors.New("album creation returned no key")
	}
	ev.logf("created album")
	albumKeyOf := map[string]string{}
	for i := 0; i < len(allKeys); i += conf.Transfer.AlbumBatch {
		end := i + conf.Transfer.AlbumBatch
		if end > len(allKeys) {
			end = len(allKeys)
		}
		r, err := ph.rpc(ctx, []rpcCall{{"E1Cajb", []any{allKeys[i:end], album}}})
		if err != nil {
			return "", err
		}
		walkAlbumKeys(idx(r["E1Cajb"], 2), albumKeyOf)
	}
	ev.logf(fmt.Sprintf("added %d item(s) to album", len(allKeys)))

	albumJSON, _ := json.Marshal(album)
	var sharePayload any
	if err := json.Unmarshal([]byte(fmt.Sprintf(albumShare, albumJSON)), &sharePayload); err != nil {
		return "", err
	}
	sr, err := ph.rpc(ctx, []rpcCall{{"SFKp8c", sharePayload}})
	if err != nil {
		return "", err
	}
	sh := sr["SFKp8c"]
	skey := idx(sh, 0)
	short := str(idx(sh, 1))
	auth := idx(sh, 4)
	if skey == nil || auth == nil {
		return "", errors.New("share RPC returned nothing - session tokens are likely stale")
	}
	ev.logf("shared album: " + short)
	ev.progress("album", 1, 1)
	if _, err := ph.rpc(ctx, []rpcCall{{"wGF44d", []any{[]any{skey}, auth, time.Now().UnixMilli(), []any{1}}}}); err != nil {
		return "", err
	}

	ev.progress("verify", 0, len(allKeys))
	wantKeys := map[string]bool{}
	for _, v := range albumKeyOf {
		wantKeys[v] = true
	}
	found := map[string]string{}
	complete := false
	for attempt := 0; attempt < conf.Transfer.VerifyAttempts; attempt++ {
		lst, err := ph.rpc(ctx, []rpcCall{
			{"UJlKrf", []any{skey, auth}},
			{"snAcKc", []any{skey, nil, nil, auth}},
		})
		if err != nil {
			return "", err
		}
		found = map[string]string{}
		walkURLs(lst["snAcKc"], found)
		have := 0
		for k := range wantKeys {
			if _, ok := found[k]; ok {
				have++
			}
		}
		ev.progress("verify", have, len(allKeys))
		if have == len(wantKeys) {
			complete = true
			break
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(secs(conf.Transfer.VerifyIntervalS)):
		}
	}
	if !complete {
		return "", errors.New("some uploaded items never showed up in the shared album listing")
	}
	if _, err := ph.rpc(ctx, []rpcCall{{"CkpYK", []any{[]any{[]any{skey}, nil, 1, auth, 1, 0}}}}); err != nil {
		return "", err
	}

	urls := map[*chunk]string{}
	for _, t := range plan {
		for _, c := range t.chunks {
			ak, ok := albumKeyOf[c.mediaKey]
			if !ok {
				return "", fmt.Errorf("no album key for %s", c.file)
			}
			u, ok := found[ak]
			if !ok {
				return "", fmt.Errorf("no url for %s", c.file)
			}
			urls[c] = wrapGoogle(u + "=d")
		}
	}

	outl := append([]string{}, mlines...)
	for _, t := range plan {
		lines := writeTrack(t, urls, cl)
		fn := t.name + ".m3u8"
		if err := os.WriteFile(filepath.Join(outDir, fn), []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
			return "", err
		}
		old := outl[t.lineIdx]
		if strings.HasPrefix(old, "#EXT-X-MEDIA") {
			outl[t.lineIdx] = uriRe.ReplaceAllString(old, `URI="`+fn+`"`)
		} else {
			outl[t.lineIdx] = fn
		}
	}
	masterPath := filepath.Join(outDir, "master.m3u8")
	if err := os.WriteFile(masterPath, []byte(strings.Join(outl, "\n")+"\n"), 0o644); err != nil {
		return "", err
	}
	ev.logf("done")
	return masterPath, nil
}

func writeTrack(t *track, urls map[*chunk]string, cl int64) []string {
	lines := []string{"#EXTM3U"}
	lines = append(lines, t.head...)
	chunks := t.chunks
	if t.enc {
		il := chunks[0].initLen
		if il > 0 {
			lines = append(lines, fmt.Sprintf(`#EXT-X-MAP:URI="%s",BYTERANGE="%d@%d"`, urls[chunks[0]], il, cl))
		}
		for ci, c := range chunks {
			u := urls[c]
			cur := cl
			if ci == 0 {
				cur += il
			}
			for i, s := range c.segs {
				for _, p := range s.pending {
					if !strings.HasPrefix(p, "#EXT-X-KEY") {
						lines = append(lines, p)
					}
				}
				if s.extinf != "" {
					lines = append(lines, s.extinf)
				}
				pn := c.plain[i]
				lines = append(lines, fmt.Sprintf("#EXT-X-BYTERANGE:%d@%d", pn, cur), u)
				cur += pn
			}
		}
		return append(lines, t.tail...)
	}
	firstChunk := map[string]int{}
	for ci, c := range chunks {
		if _, ok := firstChunk[c.uri]; !ok {
			firstChunk[c.uri] = ci
		}
	}
	var lastMap *mapRef
	for _, c := range chunks {
		u := urls[c]
		for _, s := range c.segs {
			lines = append(lines, s.pending...)
			if s.mp != nil && (lastMap == nil || *s.mp != *lastMap) {
				if ci, ok := firstChunk[s.mp.uri]; ok {
					fc := chunks[ci]
					lines = append(lines, fmt.Sprintf(`#EXT-X-MAP:URI="%s",BYTERANGE="%d@%d"`, urls[fc], s.mp.length, cl+s.mp.off-fc.ca))
				} else {
					lines = append(lines, fmt.Sprintf(`#EXT-X-MAP:URI="%s",BYTERANGE="%d@%d"`, urls[chunks[0]], s.mp.length, cl))
				}
				lastMap = s.mp
			}
			if s.extinf != "" {
				lines = append(lines, s.extinf)
			}
			lines = append(lines, fmt.Sprintf("#EXT-X-BYTERANGE:%d@%d", s.n, cl+s.off-c.ca+c.shift), u)
		}
	}
	return append(lines, t.tail...)
}
