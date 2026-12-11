package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"
)

type pathsConf struct {
	Creds        string `json:"creds"`
	GotohpCLI    string `json:"gotohp_cli"`
	GotohpConfig string `json:"gotohp_config"`
	Ffmpeg       string `json:"ffmpeg"`
	Ffprobe      string `json:"ffprobe"`
}

type limitsConf struct {
	MinFreeGB        int `json:"min_free_gb"`
	MaxActiveJobs    int `json:"max_active_jobs"`
	CredsMaxAgeMin   int `json:"creds_max_age_min"`
	MaxBodyKB        int `json:"max_body_kb"`
	MaxHeaderLen     int `json:"max_header_len"`
	MaxNameLen       int `json:"max_name_len"`
	AuthFailDelayMs  int `json:"auth_fail_delay_ms"`
	SpaceCheckMB     int `json:"space_check_mb"`
	SpaceReserveMult int `json:"space_reserve_mult"`
}

type transferConf struct {
	ChunkMB          int    `json:"chunk_mb"`
	DownloadWorkers  int    `json:"download_workers"`
	PieceWorkers     int    `json:"piece_workers"`
	ReadStepMB       int    `json:"read_step_mb"`
	SizeProbeWorkers int    `json:"size_probe_workers"`
	UploadProcs      int    `json:"upload_procs"`
	UploadBatch      int    `json:"upload_batch"`
	UploadQueue      int    `json:"upload_queue"`
	UploadLingerMs   int    `json:"upload_linger_ms"`
	UploadAttempts   int    `json:"upload_attempts"`
	UploadRetryBase  int    `json:"upload_retry_base_sec"`
	UploadRetryStep  int    `json:"upload_retry_step_sec"`
	GotohpThreads    int    `json:"gotohp_threads"`
	AlbumBatch       int    `json:"album_batch"`
	VerifyAttempts   int    `json:"verify_attempts"`
	VerifyIntervalS  int    `json:"verify_interval_sec"`
	CoverPx          int    `json:"cover_px"`
	WrapBase         string `json:"wrap_base"`
	AlbumPrefix      string `json:"album_prefix"`
}

type httpConf struct {
	UserAgent         string `json:"user_agent"`
	IPv4Only          bool   `json:"ipv4_only"`
	DialTimeoutSec    int    `json:"dial_timeout_sec"`
	TLSTimeoutSec     int    `json:"tls_timeout_sec"`
	HeaderTimeoutSec  int    `json:"header_timeout_sec"`
	IdleTimeoutSec    int    `json:"idle_timeout_sec"`
	MaxIdleConns      int    `json:"max_idle_conns"`
	MaxIdlePerHost    int    `json:"max_idle_per_host"`
	FetchTimeoutSec   int    `json:"fetch_timeout_sec"`
	RangeTimeoutSec   int    `json:"range_timeout_sec"`
	SizeTimeoutSec    int    `json:"size_timeout_sec"`
	RPCTimeoutSec     int    `json:"rpc_timeout_sec"`
	RangeRetries      int    `json:"range_retries"`
	SizeRetries       int    `json:"size_retries"`
	GotohpRetries     int    `json:"gotohp_retries"`
	RetryMaxBackoffS  int    `json:"retry_max_backoff_sec"`
	ReadHeaderTimeout int    `json:"server_read_header_timeout_sec"`
	ShutdownTimeout   int    `json:"server_shutdown_timeout_sec"`
}

type remuxConf struct {
	SegmentSec        int `json:"segment_sec"`
	FallbackBandwidth int `json:"fallback_bandwidth"`
	FallbackWidth     int `json:"fallback_width"`
	FallbackHeight    int `json:"fallback_height"`
}

type jobsConf struct {
	LogKeep int                `json:"log_keep"`
	LogTail int                `json:"log_tail"`
	Weights map[string]weights `json:"weights"`
}

type renewConf struct {
	Enabled         bool   `json:"enabled"`
	IntervalMin     int    `json:"interval_min"`
	RetrySec        int    `json:"retry_sec"`
	ChromePath      string `json:"chrome_path"`
	ProfileDir      string `json:"profile_dir"`
	Headless        bool   `json:"headless"`
	NoSandbox       bool   `json:"no_sandbox"`
	Xvfb            bool   `json:"xvfb"`
	XvfbPath        string `json:"xvfb_path"`
	XvfbDisplay     string `json:"xvfb_display"`
	XvfbWaitMs      int    `json:"xvfb_wait_ms"`
	PageTimeoutSec  int    `json:"page_timeout_sec"`
	SettleMs        int    `json:"settle_ms"`
	CaptureWaitSec  int    `json:"capture_wait_sec"`
	NudgeWaitSec    int    `json:"nudge_wait_sec"`
	LoginTimeoutMin int    `json:"login_timeout_min"`
	WindowWidth     int    `json:"window_width"`
	WindowHeight    int    `json:"window_height"`
	Locale          string `json:"locale"`
}

type loginConf struct {
	Headless        bool `json:"headless"`
	FrameQuality    int  `json:"frame_quality"`
	EveryNthFrame   int  `json:"every_nth_frame"`
	PollMs          int  `json:"poll_ms"`
	OnboardingSteps int  `json:"onboarding_steps"`
	OnboardingWait  int  `json:"onboarding_wait_ms"`
	MaxInputKB      int  `json:"max_input_kb"`
	CloseDelayMs    int  `json:"close_delay_ms"`
}

type gotohpConf struct {
	AutoDownload       bool   `json:"auto_download"`
	Version            string `json:"version"`
	BaseURL            string `json:"base_url"`
	DownloadTimeoutSec int    `json:"download_timeout_sec"`
	UseQuota           bool   `json:"use_quota"`
	Saver              bool   `json:"saver"`
}

type config struct {
	Listen   string       `json:"listen"`
	BaseDir  string       `json:"base_dir"`
	Password string       `json:"password"`
	Paths    pathsConf    `json:"paths"`
	Limits   limitsConf   `json:"limits"`
	Transfer transferConf `json:"transfer"`
	HTTP     httpConf     `json:"http"`
	Remux    remuxConf    `json:"remux"`
	Jobs     jobsConf     `json:"jobs"`
	Renew    renewConf    `json:"renew"`
	Login    loginConf    `json:"login"`
	Gotohp   gotohpConf   `json:"gotohp"`
}

var conf config

func defaultConfig() config {
	return config{
		Listen:  "127.0.0.1:10260",
		BaseDir: "/opt/aurora",
		Paths: pathsConf{
			Ffmpeg:  "ffmpeg",
			Ffprobe: "ffprobe",
		},
		Limits: limitsConf{
			MinFreeGB:        20,
			MaxActiveJobs:    2,
			CredsMaxAgeMin:   60,
			MaxBodyKB:        64,
			MaxHeaderLen:     500,
			MaxNameLen:       120,
			AuthFailDelayMs:  1000,
			SpaceCheckMB:     64,
			SpaceReserveMult: 2,
		},
		Transfer: transferConf{
			ChunkMB:          32,
			DownloadWorkers:  10,
			PieceWorkers:     16,
			ReadStepMB:       32,
			SizeProbeWorkers: 32,
			UploadProcs:      2,
			UploadBatch:      8,
			UploadQueue:      16,
			UploadLingerMs:   1000,
			UploadAttempts:   6,
			UploadRetryBase:  3,
			UploadRetryStep:  3,
			GotohpThreads:    8,
			AlbumBatch:       150,
			VerifyAttempts:   8,
			VerifyIntervalS:  4,
			CoverPx:          5000,
			WrapBase:         "https://totallyacdn.fun/google/",
			AlbumPrefix:      "aurora-",
		},
		HTTP: httpConf{
			UserAgent:         "Mozilla/5.0",
			IPv4Only:          true,
			DialTimeoutSec:    30,
			TLSTimeoutSec:     20,
			HeaderTimeoutSec:  120,
			IdleTimeoutSec:    60,
			MaxIdleConns:      256,
			MaxIdlePerHost:    64,
			FetchTimeoutSec:   60,
			RangeTimeoutSec:   300,
			SizeTimeoutSec:    120,
			RPCTimeoutSec:     300,
			RangeRetries:      6,
			SizeRetries:       4,
			GotohpRetries:     3,
			RetryMaxBackoffS:  20,
			ReadHeaderTimeout: 30,
			ShutdownTimeout:   5,
		},
		Remux: remuxConf{
			SegmentSec:        6,
			FallbackBandwidth: 4000000,
			FallbackWidth:     1280,
			FallbackHeight:    720,
		},
		Jobs: jobsConf{
			LogKeep: 60,
			LogTail: 25,
			Weights: map[string]weights{
				"mirror": {Fetch: 0, Prep: 3, Transfer: 92, Finish: 5},
				"upload": {Fetch: 0, Prep: 8, Transfer: 87, Finish: 5},
				"link":   {Fetch: 25, Prep: 5, Transfer: 65, Finish: 5},
			},
		},
		Renew: renewConf{
			Enabled:         true,
			IntervalMin:     30,
			RetrySec:        300,
			Headless:        false,
			NoSandbox:       os.Geteuid() == 0,
			Xvfb:            true,
			XvfbPath:        "Xvfb",
			XvfbDisplay:     ":97",
			XvfbWaitMs:      1000,
			PageTimeoutSec:  60,
			SettleMs:        6000,
			CaptureWaitSec:  10,
			NudgeWaitSec:    4,
			LoginTimeoutMin: 10,
			WindowWidth:     1280,
			WindowHeight:    860,
			Locale:          "en-US",
		},
		Login: loginConf{
			Headless:        false,
			FrameQuality:    60,
			EveryNthFrame:   1,
			PollMs:          1000,
			OnboardingSteps: 8,
			OnboardingWait:  2500,
			MaxInputKB:      64,
			CloseDelayMs:    2000,
		},
		Gotohp: gotohpConf{
			AutoDownload:       true,
			Version:            "v0.11.0",
			BaseURL:            "https://github.com/xob0t/gotohp/releases/download",
			DownloadTimeoutSec: 300,
			UseQuota:           false,
			Saver:              false,
		},
	}
}

func stripJSONComments(in []byte) []byte {
	out := make([]byte, 0, len(in))
	inStr := false
	for i := 0; i < len(in); i++ {
		c := in[i]
		if inStr {
			out = append(out, c)
			if c == '\\' && i+1 < len(in) {
				i++
				out = append(out, in[i])
			} else if c == '"' {
				inStr = false
			}
			continue
		}
		switch {
		case c == '"':
			inStr = true
			out = append(out, c)
		case c == '/' && i+1 < len(in) && in[i+1] == '/':
			for i < len(in) && in[i] != '\n' {
				i++
			}
			if i < len(in) {
				out = append(out, '\n')
			}
		case c == '/' && i+1 < len(in) && in[i+1] == '*':
			i += 2
			for i < len(in) && !(in[i] == '*' && i+1 < len(in) && in[i+1] == '/') {
				if in[i] == '\n' {
					out = append(out, '\n')
				}
				i++
			}
			i++
		default:
			out = append(out, c)
		}
	}
	return out
}

func loadConfig(path string, needPassword bool) (config, error) {
	c := defaultConfig()
	raw, err := os.ReadFile(path)
	if err != nil {
		return c, fmt.Errorf("read config %s: %w", path, err)
	}
	raw = stripJSONComments(raw)
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		return c, fmt.Errorf("parse config %s: %w", path, err)
	}
	if v := os.Getenv("AURORA_PASSWORD"); v != "" {
		c.Password = v
	}
	if c.Renew.ProfileDir == "" {
		c.Renew.ProfileDir = filepath.Join(c.BaseDir, "pw-profile")
	}
	if c.Paths.Creds == "" {
		c.Paths.Creds = filepath.Join(c.BaseDir, "creds.json")
	}
	if c.Paths.GotohpConfig == "" {
		c.Paths.GotohpConfig = filepath.Join(c.BaseDir, "gotohp.config")
	}
	if c.Paths.GotohpCLI == "" {
		name := "gotohp-cli"
		if runtime.GOOS == "windows" {
			name += ".exe"
		}
		c.Paths.GotohpCLI = filepath.Join(c.BaseDir, "bin", name)
	}
	if err := c.validate(needPassword); err != nil {
		return c, fmt.Errorf("config %s: %w", path, err)
	}
	return c, nil
}

func (c config) validate(needPassword bool) error {
	if needPassword && c.Password == "" {
		return errors.New("password is empty")
	}
	if c.Listen == "" || c.BaseDir == "" {
		return errors.New("listen and base_dir are required")
	}
	positives := map[string]int{
		"limits.min_free_gb":               c.Limits.MinFreeGB,
		"limits.max_active_jobs":           c.Limits.MaxActiveJobs,
		"limits.creds_max_age_min":         c.Limits.CredsMaxAgeMin,
		"limits.max_body_kb":               c.Limits.MaxBodyKB,
		"limits.max_header_len":            c.Limits.MaxHeaderLen,
		"limits.max_name_len":              c.Limits.MaxNameLen,
		"limits.space_check_mb":            c.Limits.SpaceCheckMB,
		"limits.space_reserve_mult":        c.Limits.SpaceReserveMult,
		"transfer.chunk_mb":                c.Transfer.ChunkMB,
		"transfer.download_workers":        c.Transfer.DownloadWorkers,
		"transfer.piece_workers":           c.Transfer.PieceWorkers,
		"transfer.read_step_mb":            c.Transfer.ReadStepMB,
		"transfer.size_probe_workers":      c.Transfer.SizeProbeWorkers,
		"transfer.upload_procs":            c.Transfer.UploadProcs,
		"transfer.upload_batch":            c.Transfer.UploadBatch,
		"transfer.upload_queue":            c.Transfer.UploadQueue,
		"transfer.upload_attempts":         c.Transfer.UploadAttempts,
		"transfer.gotohp_threads":          c.Transfer.GotohpThreads,
		"transfer.album_batch":             c.Transfer.AlbumBatch,
		"transfer.verify_attempts":         c.Transfer.VerifyAttempts,
		"transfer.cover_px":                c.Transfer.CoverPx,
		"http.dial_timeout_sec":            c.HTTP.DialTimeoutSec,
		"http.fetch_timeout_sec":           c.HTTP.FetchTimeoutSec,
		"http.range_timeout_sec":           c.HTTP.RangeTimeoutSec,
		"http.size_timeout_sec":            c.HTTP.SizeTimeoutSec,
		"http.rpc_timeout_sec":             c.HTTP.RPCTimeoutSec,
		"http.range_retries":               c.HTTP.RangeRetries,
		"http.size_retries":                c.HTTP.SizeRetries,
		"http.gotohp_retries":              c.HTTP.GotohpRetries,
		"http.retry_max_backoff_sec":       c.HTTP.RetryMaxBackoffS,
		"remux.segment_sec":                c.Remux.SegmentSec,
		"jobs.log_keep":                    c.Jobs.LogKeep,
		"jobs.log_tail":                    c.Jobs.LogTail,
		"http.server_shutdown_timeout_sec": c.HTTP.ShutdownTimeout,
		"renew.interval_min":               c.Renew.IntervalMin,
		"renew.retry_sec":                  c.Renew.RetrySec,
		"renew.xvfb_wait_ms":               c.Renew.XvfbWaitMs,
		"renew.page_timeout_sec":           c.Renew.PageTimeoutSec,
		"renew.settle_ms":                  c.Renew.SettleMs,
		"renew.capture_wait_sec":           c.Renew.CaptureWaitSec,
		"renew.nudge_wait_sec":             c.Renew.NudgeWaitSec,
		"renew.login_timeout_min":          c.Renew.LoginTimeoutMin,
		"renew.window_width":               c.Renew.WindowWidth,
		"renew.window_height":              c.Renew.WindowHeight,
		"login.frame_quality":              c.Login.FrameQuality,
		"login.every_nth_frame":            c.Login.EveryNthFrame,
		"login.poll_ms":                    c.Login.PollMs,
		"login.onboarding_steps":           c.Login.OnboardingSteps,
		"login.onboarding_wait_ms":         c.Login.OnboardingWait,
		"login.max_input_kb":               c.Login.MaxInputKB,
		"login.close_delay_ms":             c.Login.CloseDelayMs,
		"gotohp.download_timeout_sec":      c.Gotohp.DownloadTimeoutSec,
	}
	for k, v := range positives {
		if v <= 0 {
			return fmt.Errorf("%s must be greater than 0", k)
		}
	}
	if c.Transfer.CoverPx%8 != 0 {
		return errors.New("transfer.cover_px must be a multiple of 8")
	}
	for _, k := range []string{"mirror", "upload", "link"} {
		if _, ok := c.Jobs.Weights[k]; !ok {
			return fmt.Errorf("jobs.weights.%s is missing", k)
		}
	}
	return nil
}

func secs(n int) time.Duration {
	return time.Duration(n) * time.Second
}

func millis(n int) time.Duration {
	return time.Duration(n) * time.Millisecond
}
