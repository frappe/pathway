package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strings"
	"time"
)

// Dynamic is the TUNED half: knobs an operator turns while the fleet runs, in a JSON file re-read
// on SIGUSR1. Everything here can change under a live request without it noticing — identity,
// secrets and paths stay in the environment because changing those makes it a different process.
type Dynamic struct {
	LogLevel string `json:"log_level"`

	// Middleware is the data-path chain, in order. Empty means the built-in order for this plane.
	// A name that is not registered is REFUSED and the running chain is kept.
	Middleware []string `json:"middleware"`
	Transforms []string `json:"transforms"`

	// SyntheticSessionTTL is how long a caller that names no session is pinned to one engine.
	// "0" balances every such request; "30m" is the pre-2026-08 behaviour. The reason this file
	// exists at all: it was already documented as a knob and still needed a re-provision to turn.
	SyntheticSessionTTL string `json:"synthetic_session_ttl"`

	// CapacityWait is how long a request waits for a slot when every upstream of its model is at
	// capacity, before the 429. "0" refuses at once.
	CapacityWait string `json:"capacity_wait"`

	// RouteTableTTL is how long a model's route table is kept in the process once read, which is
	// how late a push can reach a pick. "0" reads the store on every pick.
	RouteTableTTL string `json:"route_table_ttl"`

	MaxBodyBytes        int64  `json:"max_body_bytes"`
	UpstreamReadTimeout string `json:"upstream_read_timeout"`
	RealtimeMaxDuration string `json:"realtime_max_duration"`
	RealtimeBillEvery   string `json:"realtime_bill_every"`
	UpstreamTLSVerify   *bool  `json:"upstream_tls_verify"`
	// UpstreamKeepaliveTimeout is how long an unused upstream connection is kept before it is
	// closed; the next request to that host then pays a dial and a TLS handshake.
	UpstreamKeepaliveTimeout string `json:"upstream_keepalive_timeout"`

	DrainTimeout   string `json:"drain_timeout"`
	LameDuck       string `json:"lame_duck"`
	UpgradeTimeout string `json:"upgrade_timeout"`

	// UsageRetention is how long a drain the control plane has acknowledged stays in Redis before
	// it expires — what a control plane restored from backup could read back.
	UsageRetention string `json:"usage_retention"`

	// UsageSpool is the file a request's usage is appended to when the store is down, replayed
	// once it answers; UsageSpoolMaxBytes caps it, past which usage is logged and dropped.
	UsageSpool         string `json:"usage_spool"`
	UsageSpoolMaxBytes int64  `json:"usage_spool_max_bytes"`

	// Maintenance refuses new requests with a 503 while in-flight ones finish. In the file, not
	// behind an endpoint, so a box restarted while in maintenance comes back still in it.
	Maintenance bool `json:"maintenance"`

	// IsolateCaches gives every tenant its own prompt-cache partition, at an engine (cachesalt)
	// and at a vendor (cachekey), at the cost of cross-tenant cache hits. A bool rather than two
	// names in Transforms: the control plane renders no list, since a list would freeze the order
	// against a newer binary.
	IsolateCaches bool `json:"isolate_caches"`

	// StreamTimeline leaves one process-log line per hop with when each read of the body arrived:
	// where in a stream a stall was. Off, nothing is kept; the access line never carries it.
	StreamTimeline bool `json:"stream_timeline"`
}

// cachePartitions are the transforms IsolateCaches appends, after the defaults and unless named.
var cachePartitions = []string{"cachesalt", "cachekey"}

func withCachePartitions(names []string) []string {
	names = slices.Clone(names)
	for _, name := range cachePartitions {
		if !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	return names
}

// Resolved is Dynamic with every string parsed once, so the request path never parses a duration.
type Resolved struct {
	LogLevel   slog.Level
	Middleware []string
	Transforms []string

	SyntheticSessionTTL time.Duration
	CapacityWait        time.Duration
	RouteTableTTL       time.Duration
	MaxBodyBytes        int64
	UpstreamReadTimeout time.Duration
	RealtimeMaxDuration time.Duration
	RealtimeBillEvery   time.Duration
	UpstreamTLSVerify   bool

	UpstreamKeepaliveTimeout time.Duration

	DrainTimeout   time.Duration
	LameDuck       time.Duration
	UpgradeTimeout time.Duration

	UsageRetention time.Duration

	UsageSpool         string
	UsageSpoolMaxBytes int64

	Maintenance    bool
	IsolateCaches  bool
	StreamTimeline bool
}

// Defaults are what a box with no config file runs, and what any field the file omits falls back
// to. A missing file is not an error: a freshly provisioned box serves before anyone has tuned it.
func Defaults() Resolved {
	return Resolved{
		LogLevel:            slog.LevelInfo,
		Transforms:          []string{"providerbody", "modelmap", "streamusage", "servicetier", "fallbackeffort", "vendorfields"},
		SyntheticSessionTTL: 0,
		RouteTableTTL:       time.Second,
		MaxBodyBytes:        32 << 20,
		UpstreamReadTimeout: 600 * time.Second,
		RealtimeMaxDuration: 4 * time.Hour,
		RealtimeBillEvery:   10 * time.Second,
		UpstreamTLSVerify:   false,
		DrainTimeout:        630 * time.Second,

		UpstreamKeepaliveTimeout: 300 * time.Second,
		LameDuck:                 5 * time.Second,
		UpgradeTimeout:           30 * time.Second,
		UsageRetention:           3 * 24 * time.Hour,
		UsageSpool:               "/var/lib/pathway/usage-spool.jsonl",
		UsageSpoolMaxBytes:       1 << 30,
	}
}

// Resolve parses a Dynamic over the given base, returning the first error rather than a partly
// applied config. All-or-nothing on purpose: half a config file is not a state anyone asked for,
// and the caller keeps what it already had.
func (d Dynamic) Resolve(base Resolved) (Resolved, error) {
	out := base
	var err error

	if raw := strings.TrimSpace(d.LogLevel); raw != "" {
		if out.LogLevel, err = parseLevelStrict(raw); err != nil {
			return Resolved{}, err
		}
	}
	if d.Middleware != nil {
		out.Middleware = d.Middleware
	}
	if d.Transforms != nil {
		out.Transforms = d.Transforms
	}
	for _, field := range []struct {
		name   string
		raw    string
		target *time.Duration
	}{
		{"synthetic_session_ttl", d.SyntheticSessionTTL, &out.SyntheticSessionTTL},
		{"capacity_wait", d.CapacityWait, &out.CapacityWait},
		{"route_table_ttl", d.RouteTableTTL, &out.RouteTableTTL},
		{"upstream_read_timeout", d.UpstreamReadTimeout, &out.UpstreamReadTimeout},
		{"realtime_max_duration", d.RealtimeMaxDuration, &out.RealtimeMaxDuration},
		{"realtime_bill_every", d.RealtimeBillEvery, &out.RealtimeBillEvery},
		{"upstream_keepalive_timeout", d.UpstreamKeepaliveTimeout, &out.UpstreamKeepaliveTimeout},
		{"drain_timeout", d.DrainTimeout, &out.DrainTimeout},
		{"lame_duck", d.LameDuck, &out.LameDuck},
		{"upgrade_timeout", d.UpgradeTimeout, &out.UpgradeTimeout},
		{"usage_retention", d.UsageRetention, &out.UsageRetention},
	} {
		if strings.TrimSpace(field.raw) == "" {
			continue
		}
		value, err := parseDurationStrict(field.raw)
		if err != nil {
			return Resolved{}, fmt.Errorf("%s: %w", field.name, err)
		}
		*field.target = value
	}
	if d.MaxBodyBytes != 0 {
		if d.MaxBodyBytes < 0 {
			return Resolved{}, errors.New("max_body_bytes must be positive")
		}
		out.MaxBodyBytes = d.MaxBodyBytes
	}
	if path := strings.TrimSpace(d.UsageSpool); path != "" {
		out.UsageSpool = path
	}
	if d.UsageSpoolMaxBytes != 0 {
		if d.UsageSpoolMaxBytes < 0 {
			return Resolved{}, errors.New("usage_spool_max_bytes must be positive")
		}
		out.UsageSpoolMaxBytes = d.UsageSpoolMaxBytes
	}
	if d.UpstreamTLSVerify != nil {
		out.UpstreamTLSVerify = *d.UpstreamTLSVerify
	}
	out.Maintenance = d.Maintenance
	out.IsolateCaches = d.IsolateCaches
	out.StreamTimeline = d.StreamTimeline
	if out.IsolateCaches {
		out.Transforms = withCachePartitions(out.Transforms)
	}
	return out, nil
}

// ReadFile parses the tunables file. A missing file is the zero Dynamic and no error — every field
// then falls back to its default.
func ReadFile(path string) (Dynamic, error) {
	raw, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return Dynamic{}, nil
	}
	if err != nil {
		return Dynamic{}, err
	}
	var dynamic Dynamic
	decoder := json.NewDecoder(strings.NewReader(string(raw)))
	// An unknown key is a typo, and a silently ignored typo is a knob someone believes they turned.
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&dynamic); err != nil {
		return Dynamic{}, err
	}
	return dynamic, nil
}
