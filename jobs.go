package main

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

type Parts struct {
	Fetch  float64 `json:"fetch"`
	Prep   float64 `json:"prep"`
	Dl     float64 `json:"dl"`
	Up     float64 `json:"up"`
	Finish float64 `json:"finish"`
}

type Job struct {
	ID         string   `json:"id"`
	Kind       string   `json:"kind"`
	Name       string   `json:"name"`
	Status     string   `json:"status"`
	Stage      string   `json:"stage"`
	StageLabel string   `json:"stage_label,omitempty"`
	Log        []string `json:"log"`
	MasterURL  *string  `json:"master_url"`
	Error      *string  `json:"error"`
	Created    float64  `json:"created"`
	Updated    float64  `json:"updated"`
	Percent    int      `json:"percent"`
	Parts      Parts    `json:"parts"`
	BytesDone  int64    `json:"bytes_done"`
	BytesTotal int64    `json:"bytes_total"`
}

type weights struct {
	Fetch    float64 `json:"fetch"`
	Prep     float64 `json:"prep"`
	Transfer float64 `json:"transfer"`
	Finish   float64 `json:"finish"`
}

var stageLabels = map[string]string{
	"queued":    "Waiting for a free slot",
	"receiving": "Receiving file",
	"fetch":     "Fetching the video from the link",
	"repackage": "Repackaging video",
	"plan":      "Reading the playlist",
	"transfer":  "Uploading",
	"album":     "Finishing up",
	"verify":    "Verifying",
	"done":      "Done",
	"failed":    "Failed",
}

type store struct {
	mu       sync.Mutex
	jobs     map[string]*Job
	stateDir string
}

func newStore(stateDir string) *store {
	return &store{jobs: map[string]*Job{}, stateDir: stateDir}
}

func nowSec() float64 {
	return float64(time.Now().UnixNano()) / 1e9
}

func newID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (s *store) persist(j *Job) {
	data, err := json.Marshal(j)
	if err != nil {
		return
	}
	path := filepath.Join(s.stateDir, j.ID+".json")
	tmp := path + ".tmp"
	if os.WriteFile(tmp, data, 0o644) == nil {
		_ = os.Rename(tmp, path)
	}
}

func (s *store) create(kind, name string) string {
	id := newID()
	j := &Job{
		ID: id, Kind: kind, Name: name, Status: "queued", Stage: "queued",
		Log: []string{}, Created: nowSec(), Updated: nowSec(),
	}
	s.mu.Lock()
	s.jobs[id] = j
	s.persist(j)
	s.mu.Unlock()
	return id
}

func (s *store) remove(id string) {
	s.mu.Lock()
	delete(s.jobs, id)
	s.mu.Unlock()
	_ = os.Remove(filepath.Join(s.stateDir, id+".json"))
}

func recompute(j *Job) {
	if j.Status == "done" {
		j.Percent = 100
		return
	}
	w, ok := conf.Jobs.Weights[j.Kind]
	if !ok {
		w = conf.Jobs.Weights["mirror"]
	}
	total := w.Fetch*j.Parts.Fetch + w.Prep*j.Parts.Prep + w.Transfer*(j.Parts.Dl+j.Parts.Up)/2 + w.Finish*j.Parts.Finish
	if total > 99 {
		total = 99
	}
	j.Percent = int(total)
}

func (s *store) update(id string, persist bool, fn func(*Job)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return
	}
	fn(j)
	j.Updated = nowSec()
	recompute(j)
	if persist || j.Status == "done" || j.Status == "failed" {
		s.persist(j)
	}
}

func (s *store) addLog(id, msg string) {
	s.update(id, false, func(j *Job) {
		j.Log = append(j.Log, time.Now().Format("15:04:05")+" "+msg)
		if keep := conf.Jobs.LogKeep; len(j.Log) > keep {
			j.Log = j.Log[len(j.Log)-keep:]
		}
	})
}

func (s *store) setPhase(id, phase string, done, total int) {
	frac := 1.0
	if total > 0 {
		frac = float64(done) / float64(total)
	}
	s.update(id, false, func(j *Job) {
		switch phase {
		case "download":
			j.Stage = "transfer"
			j.Parts.Prep = 1
			j.Parts.Dl = frac
		case "upload":
			j.Stage = "transfer"
			j.Parts.Prep = 1
			j.Parts.Up = frac
		case "album":
			j.Stage = "album"
			j.Parts.Dl, j.Parts.Up = 1, 1
			j.Parts.Finish = 0.3 * frac
		case "verify":
			j.Stage = "verify"
			j.Parts.Finish = 0.3 + 0.7*frac
		}
	})
}

func (s *store) finishOK(id string) {
	s.update(id, true, func(j *Job) {
		u := "/m/" + id + "/master.m3u8"
		j.Status, j.Stage, j.MasterURL = "done", "done", &u
		j.Parts = Parts{1, 1, 1, 1, 1}
	})
}

func (s *store) finishFail(id string, err error) {
	msg := err.Error()
	if len(msg) > 300 {
		msg = msg[:300]
	}
	s.addLog(id, "ERROR: "+err.Error())
	s.update(id, true, func(j *Job) {
		j.Status, j.Stage, j.Error = "failed", "failed", &msg
	})
}

func (s *store) snapshot(id string) (Job, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	j, ok := s.jobs[id]
	if !ok {
		return Job{}, false
	}
	cp := *j
	if label, ok := stageLabels[cp.Stage]; ok {
		cp.StageLabel = label
	} else {
		cp.StageLabel = cp.Stage
	}
	if n := conf.Jobs.LogTail; len(cp.Log) > n {
		cp.Log = append([]string{}, cp.Log[len(cp.Log)-n:]...)
	} else {
		cp.Log = append([]string{}, cp.Log...)
	}
	return cp, true
}

func (s *store) load(onInterrupted func(id string)) {
	entries, err := os.ReadDir(s.stateDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(s.stateDir, e.Name()))
		if err != nil {
			continue
		}
		var j Job
		if json.Unmarshal(data, &j) != nil || j.ID == "" {
			continue
		}
		if j.Status != "done" && j.Status != "failed" {
			msg := "interrupted by a server restart, please submit again"
			j.Status, j.Stage, j.Error = "failed", "failed", &msg
			onInterrupted(j.ID)
			s.persist(&j)
		}
		if j.Log == nil {
			j.Log = []string{}
		}
		s.jobs[j.ID] = &j
	}
}
