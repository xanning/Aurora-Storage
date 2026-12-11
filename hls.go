package main

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
)

var (
	uriRe        = regexp.MustCompile(`URI="([^"]+)"`)
	mapRangeRe   = regexp.MustCompile(`BYTERANGE="(\d+)@(\d+)"`)
	resolutionRe = regexp.MustCompile(`RESOLUTION=\d+x(\d+)`)
	ivRe         = regexp.MustCompile(`IV=0x([0-9a-fA-F]+)`)
	mediaSeqRe   = regexp.MustCompile(`#EXT-X-MEDIA-SEQUENCE:(\d+)`)
)

type mapRef struct {
	uri    string
	length int64
	off    int64
}

type segment struct {
	extinf  string
	n       int64
	off     int64
	uri     string
	pending []string
	mp      *mapRef
}

type piece struct {
	uri  string
	a, b int64
	iv   []byte
}

type initRef struct {
	uri  string
	a, b int64
}

type encInfo struct {
	key []byte
	iv  []byte
	seq int64
	iv0 []byte
}

type chunk struct {
	file     string
	uri      string
	ca, cb   int64
	segs     []segment
	pieces   []piece
	init     *initRef
	shift    int64
	enc      *encInfo
	initLen  int64
	plain    []int64
	size     int64
	mediaKey string
	path     string
}

type track struct {
	lineIdx int
	name    string
	head    []string
	tail    []string
	chunks  []*chunk
	enc     bool
}

func splitLines(text string) []string {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	return strings.Split(text, "\n")
}

func parseMedia(ctx context.Context, text, base string) (head []string, segs []segment, tail []string, err error) {
	lines := splitLines(text)
	if !strings.Contains(text, "#EXT-X-BYTERANGE") {
		var want []string
		for _, l := range lines {
			l = strings.TrimSpace(l)
			if l == "" {
				continue
			}
			if !strings.HasPrefix(l, "#") {
				want = append(want, resolveURL(base, l))
			} else if strings.HasPrefix(l, "#EXT-X-MAP") {
				if m := uriRe.FindStringSubmatch(l); m != nil {
					want = append(want, resolveURL(base, m[1]))
				}
			}
		}
		var wg sync.WaitGroup
		sem := make(chan struct{}, conf.Transfer.SizeProbeWorkers)
		var mu sync.Mutex
		var firstErr error
		for _, u := range want {
			wg.Add(1)
			sem <- struct{}{}
			go func(u string) {
				defer wg.Done()
				defer func() { <-sem }()
				if _, e := getSize(ctx, u); e != nil {
					mu.Lock()
					if firstErr == nil {
						firstErr = e
					}
					mu.Unlock()
				}
			}(u)
		}
		wg.Wait()
		if firstErr != nil {
			return nil, nil, nil, firstErr
		}
	}
	var pending []string
	var curMap *mapRef
	extinf := ""
	var brN, brO int64
	haveBR := false
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if l == "" {
			continue
		}
		switch {
		case strings.HasPrefix(l, "#EXT-X-MAP"):
			m := uriRe.FindStringSubmatch(l)
			if m == nil {
				continue
			}
			mu := resolveURL(base, m[1])
			if bm := mapRangeRe.FindStringSubmatch(l); bm != nil {
				n, _ := strconv.ParseInt(bm[1], 10, 64)
				o, _ := strconv.ParseInt(bm[2], 10, 64)
				curMap = &mapRef{uri: mu, length: n, off: o}
			} else {
				sz, e := getSize(ctx, mu)
				if e != nil {
					return nil, nil, nil, e
				}
				curMap = &mapRef{uri: mu, length: sz, off: 0}
			}
		case strings.HasPrefix(l, "#EXTINF"):
			extinf = l
		case strings.HasPrefix(l, "#EXT-X-BYTERANGE"):
			spec := strings.SplitN(l, ":", 2)[1]
			parts := strings.SplitN(spec, "@", 2)
			brN, _ = strconv.ParseInt(parts[0], 10, 64)
			brO = 0
			if len(parts) == 2 {
				brO, _ = strconv.ParseInt(parts[1], 10, 64)
			}
			haveBR = true
		case strings.HasPrefix(l, "#"):
			if l == "#EXTM3U" {
				continue
			}
			if len(segs) > 0 || extinf != "" {
				pending = append(pending, l)
			} else {
				head = append(head, l)
			}
		default:
			su := resolveURL(base, l)
			if !haveBR {
				sz, e := getSize(ctx, su)
				if e != nil {
					return nil, nil, nil, e
				}
				brN, brO = sz, 0
			}
			segs = append(segs, segment{extinf: extinf, n: brN, off: brO, uri: su, pending: pending, mp: curMap})
			pending = nil
			extinf = ""
			haveBR = false
		}
	}
	return head, segs, pending, nil
}

func buildChunks(segs []segment, limit int64) []*chunk {
	var out []*chunk
	var order []string
	groups := map[string][]segment{}
	for _, s := range segs {
		if _, ok := groups[s.uri]; !ok {
			order = append(order, s.uri)
		}
		groups[s.uri] = append(groups[s.uri], s)
	}
	for _, uri := range order {
		g := groups[uri]
		mp := g[0].mp
		start := g[0].off
		if mp != nil && mp.uri == uri && mp.off+mp.length <= g[0].off {
			start = 0
		}
		var cur []segment
		for _, s := range g {
			cur = append(cur, s)
			if s.off+s.n-start >= limit {
				out = append(out, &chunk{uri: uri, ca: start, cb: s.off + s.n, segs: cur})
				start = s.off + s.n
				cur = nil
			}
		}
		if len(cur) > 0 {
			last := cur[len(cur)-1]
			out = append(out, &chunk{uri: uri, ca: start, cb: last.off + last.n, segs: cur})
		}
	}
	return out
}

func packSegments(segs []segment, limit int64, ivFor func(int) []byte) []*chunk {
	var out []*chunk
	var cur []segment
	var pcs []piece
	var pos int64
	flush := func() {
		out = append(out, &chunk{uri: pcs[0].uri, ca: 0, cb: pos, segs: cur, pieces: pcs})
		cur, pcs, pos = nil, nil, 0
	}
	for i, x := range segs {
		cur = append(cur, segment{extinf: x.extinf, n: x.n, off: pos, uri: x.uri, pending: x.pending, mp: x.mp})
		p := piece{uri: x.uri, a: x.off, b: x.off + x.n}
		if ivFor != nil {
			p.iv = ivFor(i)
		}
		pcs = append(pcs, p)
		pos += x.n
		if pos >= limit {
			flush()
		}
	}
	if len(cur) > 0 {
		flush()
	}
	return out
}

func discreteSegments(segs []segment) bool {
	if len(segs) <= 1 {
		return false
	}
	seen := map[string]bool{}
	for _, s := range segs {
		if seen[s.uri] || s.off != 0 {
			return false
		}
		seen[s.uri] = true
	}
	return true
}

type trackRef struct {
	lineIdx int
	uri     string
	name    string
}

func discoverTracks(master string) ([]string, []trackRef) {
	lines := splitLines(master)
	var tracks []trackRef
	for i, l := range lines {
		if strings.HasPrefix(l, "#EXT-X-MEDIA") && strings.Contains(l, `URI="`) {
			if m := uriRe.FindStringSubmatch(l); m != nil {
				tracks = append(tracks, trackRef{i, m[1], "audio"})
			}
		} else if strings.HasPrefix(l, "#EXT-X-STREAM-INF") && i+1 < len(lines) {
			name := "v" + strconv.Itoa(i)
			if m := resolutionRe.FindStringSubmatch(l); m != nil {
				name = "v" + m[1]
			}
			tracks = append(tracks, trackRef{i + 1, strings.TrimSpace(lines[i+1]), name})
		}
	}
	return lines, tracks
}

func decryptCBC(data, key, iv []byte) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	n := len(data) / 16 * 16
	out := make([]byte, n)
	if n > 0 {
		cipher.NewCBCDecrypter(block, iv).CryptBlocks(out, data[:n])
	}
	if len(data)%16 == 0 && n > 0 {
		p := int(out[n-1])
		if p >= 1 && p <= 16 && p <= n {
			ok := true
			for i := n - p; i < n; i++ {
				if int(out[i]) != p {
					ok = false
					break
				}
			}
			if ok {
				out = out[:n-p]
			}
		}
	}
	return out, nil
}

func seqIV(seq int64) []byte {
	iv := make([]byte, 16)
	binary.BigEndian.PutUint64(iv[8:], uint64(seq))
	return iv
}

func parseHexIV(s string) []byte {
	if len(s)%2 == 1 {
		s = "0" + s
	}
	out := make([]byte, len(s)/2)
	for i := range out {
		v, _ := strconv.ParseUint(s[i*2:i*2+2], 16, 8)
		out[i] = byte(v)
	}
	if len(out) >= 16 {
		return out[len(out)-16:]
	}
	padded := make([]byte, 16)
	copy(padded[16-len(out):], out)
	return padded
}

func (e *encInfo) ivAt(i int) []byte {
	if e.iv != nil {
		return e.iv
	}
	return seqIV(e.seq + int64(i))
}

func describe(t string, segs []segment, chunks []*chunk) string {
	var total int64
	for _, c := range chunks {
		total += c.cb - c.ca
	}
	return fmt.Sprintf("track %s: %d segments, %d chunk(s), %.1f MB", t, len(segs), len(chunks), float64(total)/1e6)
}
