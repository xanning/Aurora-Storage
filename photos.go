package main

import (
	"bytes"
	"compress/zlib"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"hash/crc32"
	"math/rand"
	"os"
	"strconv"
	"strings"
	"sync"
)

const (
	lh3Prefix  = "https://lh3.googleusercontent.com/pw/"
	albumShare = `[null,null,[null,1,null,null,1,null,[[[1,1],1],[[1,2],1],[[2,1],1],[[2,2],1],[[3,1],1]],null,null,null,null,null,null,[1,2]],[1,[[%s],[1,2,3]],null,null,null,null,[1]],null,null,null,null,[1,2,3,5,6]]`
)

func wrapGoogle(u string) string {
	return conf.Transfer.WrapBase + strings.TrimRight(base64.URLEncoding.EncodeToString([]byte(u)), "=")
}

func makeCover() []byte {
	coverW := conf.Transfer.CoverPx
	chunk := func(t string, d []byte) []byte {
		var b bytes.Buffer
		binary.Write(&b, binary.BigEndian, uint32(len(d)))
		b.WriteString(t)
		b.Write(d)
		crc := crc32.NewIEEE()
		crc.Write([]byte(t))
		crc.Write(d)
		binary.Write(&b, binary.BigEndian, crc.Sum32())
		return b.Bytes()
	}
	var ihdr bytes.Buffer
	binary.Write(&ihdr, binary.BigEndian, uint32(coverW))
	binary.Write(&ihdr, binary.BigEndian, uint32(coverW))
	ihdr.Write([]byte{1, 0, 0, 0, 0})
	raw := make([]byte, (coverW/8+1)*coverW)
	var z bytes.Buffer
	zw, _ := zlib.NewWriterLevel(&z, zlib.BestCompression)
	zw.Write(raw)
	zw.Close()
	var out bytes.Buffer
	out.Write([]byte("\x89PNG\r\n\x1a\n"))
	out.Write(chunk("IHDR", ihdr.Bytes()))
	out.Write(chunk("IDAT", z.Bytes()))
	out.Write(chunk("IEND", nil))
	return out.Bytes()
}

type credsFile struct {
	Cookie string `json:"cookie"`
	At     string `json:"at"`
	Fsid   string `json:"fsid"`
	Bl     string `json:"bl"`
	UA     string `json:"ua"`
}

type Photos struct {
	c     credsFile
	mu    sync.Mutex
	reqid int
}

func loadPhotos(path string) (*Photos, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c credsFile
	if err := json.Unmarshal(b, &c); err != nil {
		return nil, err
	}
	return &Photos{c: c, reqid: 100000 + rand.Intn(800000)}, nil
}

func percentEncode(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-' || c == '_' || c == '.' || c == '~' {
			b.WriteByte(c)
		} else {
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}

func compactJSON(v any) (string, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return "", err
	}
	return strings.TrimRight(buf.String(), "\n"), nil
}

type rpcCall struct {
	id   string
	args any
}

func (p *Photos) rpc(ctx context.Context, calls []rpcCall) (map[string]any, error) {
	p.mu.Lock()
	p.reqid += 100000
	reqid := p.reqid
	p.mu.Unlock()
	ids := make([]string, len(calls))
	reqs := make([]any, len(calls))
	for i, c := range calls {
		ids[i] = c.id
		argStr, err := compactJSON(c.args)
		if err != nil {
			return nil, err
		}
		tag := "generic"
		if len(calls) > 1 {
			tag = strconv.Itoa(i + 1)
		}
		reqs[i] = []any{c.id, argStr, nil, tag}
	}
	freq, err := compactJSON([]any{reqs})
	if err != nil {
		return nil, err
	}
	joined := strings.Join(ids, ",")
	body := "f.req=" + percentEncode(freq) + "&at=" + percentEncode(p.c.At) + "&"
	u := "https://photos.google.com/_/PhotosUi/data/batchexecute?rpcids=" + percentEncode(joined) +
		"&source-path=%2F&f.sid=" + p.c.Fsid + "&bl=" + p.c.Bl +
		"&hl=en&soc-app=165&soc-platform=1&soc-device=1&_reqid=" + strconv.Itoa(reqid) + "&rt=c"
	s, _, r, err := doHTTP(ctx, "POST", u, []byte(body), map[string]string{
		"User-Agent":                p.c.UA,
		"Cookie":                    p.c.Cookie,
		"Origin":                    "https://photos.google.com",
		"Referer":                   "https://photos.google.com/",
		"Content-Type":              "application/x-www-form-urlencoded;charset=utf-8",
		"x-goog-ext-353267353-jspb": "[null,null,null,128907]",
		"x-same-domain":             "1",
	}, secs(conf.HTTP.RPCTimeoutSec))
	if err != nil {
		return nil, err
	}
	if s != 200 {
		return nil, fmt.Errorf("rpc %s http %d %s", joined, s, clip(string(r), 200))
	}
	out := map[string]any{}
	for _, line := range strings.Split(string(r), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "[[") {
			continue
		}
		var arr []any
		if json.Unmarshal([]byte(line), &arr) != nil {
			continue
		}
		for _, e := range arr {
			row, ok := e.([]any)
			if !ok || len(row) < 3 {
				continue
			}
			if name, _ := row[0].(string); name != "wrb.fr" {
				continue
			}
			id, _ := row[1].(string)
			if payload, ok := row[2].(string); ok && payload != "" {
				var v any
				if json.Unmarshal([]byte(payload), &v) == nil {
					out[id] = v
					continue
				}
			}
			out[id] = nil
		}
	}
	for _, c := range calls {
		if _, ok := out[c.id]; !ok {
			return nil, fmt.Errorf("rpc %s no result: %s", c.id, clip(string(r), 300))
		}
	}
	return out, nil
}

func clip(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func idx(v any, path ...int) any {
	cur := v
	for _, i := range path {
		arr, ok := cur.([]any)
		if !ok || i >= len(arr) {
			return nil
		}
		cur = arr[i]
	}
	return cur
}

func str(v any) string {
	s, _ := v.(string)
	return s
}

func walkAlbumKeys(o any, mapping map[string]string) {
	arr, ok := o.([]any)
	if !ok {
		return
	}
	if len(arr) >= 2 {
		a, aok := arr[0].(string)
		b, bok := arr[1].(string)
		if aok && bok && strings.HasPrefix(a, "AF1Qip") && strings.HasPrefix(b, "AF1Qip") {
			mapping[a] = b
			return
		}
	}
	for _, x := range arr {
		walkAlbumKeys(x, mapping)
	}
}

func walkURLs(o any, found map[string]string) {
	arr, ok := o.([]any)
	if !ok {
		return
	}
	if len(arr) > 1 {
		if k, ok := arr[0].(string); ok && strings.HasPrefix(k, "AF1Qip") {
			if inner, ok := arr[1].([]any); ok && len(inner) > 0 {
				if u, ok := inner[0].(string); ok && strings.HasPrefix(u, lh3Prefix) {
					found[k] = u
				}
			}
		}
	}
	for _, x := range arr {
		walkURLs(x, found)
	}
}
