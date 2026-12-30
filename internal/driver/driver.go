package driver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	lm "github.com/lmctl-ai/lmcode-go"
	"github.com/lmctl-ai/lminstall/programs"
)

const (
	DefaultIdleTimeout    = 30 * time.Second
	maxReadResponseBytes  = 1 * 1024 * 1024
	maxDeclaredAssetBytes = 128 * 1024 * 1024
)

var (
	sha256Digest = regexp.MustCompile(`^sha256:[0-9a-fA-F]{64}$`)
	sha512Digest = regexp.MustCompile(`^sha512:[0-9a-fA-F]{128}$`)
	nextLinkRE   = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)
	errStopped   = errors.New("rule stopped")
)

// Options configures a thin-driver plan run.
type Options struct {
	Bytecode    []byte
	Schema      []byte
	OS          string
	CPU         string
	Libc        string
	Asked       string
	HTTPClient  *http.Client
	IdleTimeout time.Duration
	OnTimeout   func(rule string, timeout time.Duration)
	Filter      []string
}

// Step records one host operation requested by a bytecode rule.
type Step struct {
	Op   string   `json:"op"`
	Args []string `json:"args,omitempty"`
}

// ProgramPlan is the dry-run output of executing one rule in plan mode.
type ProgramPlan struct {
	Program  string   `json:"program"`
	Name     string   `json:"name,omitempty"`
	Summary  string   `json:"summary,omitempty"`
	OldNames []string `json:"old_names,omitempty"`
	OS       string   `json:"os"`
	CPU      string   `json:"cpu"`
	Libc     string   `json:"libc,omitempty"`
	Version  string   `json:"version,omitempty"`
	Status   string   `json:"status"`
	Reason   string   `json:"reason,omitempty"`
	Steps    []Step   `json:"steps,omitempty"`
}

type readEnvelope struct {
	OK       bool   `json:"ok"`
	Status   int    `json:"status"`
	Body     string `json:"body"`
	Next     string `json:"next"`
	Location string `json:"location"`
}

type job struct {
	ctx        context.Context
	client     *http.Client
	osName     string
	cpu        string
	libc       string
	asked      string
	touch      func()
	timedOut   *atomic.Bool
	plan       ProgramPlan
	verified   bool
	fetched    bool
	usedNPM    bool
	stopped    bool
	stopStatus string
	stopMsg    string
}

// ParseSystem parses "os-cpu" or "os-cpu-libc" (accepting amd64/x64).
func ParseSystem(spec string) (osName, cpu, libc string, err error) {
	if spec == "" {
		osName = runtime.GOOS
		cpu = normCPU(runtime.GOARCH)
		if osName == "linux" {
			libc = detectLibc()
		}
		return osName, cpu, libc, nil
	}
	parts := strings.Split(spec, "-")
	if len(parts) < 2 || len(parts) > 3 {
		return "", "", "", fmt.Errorf("invalid system %q (expected os-cpu or os-cpu-libc)", spec)
	}
	osName = parts[0]
	if osName != "linux" && osName != "darwin" && osName != "windows" {
		return "", "", "", fmt.Errorf("unsupported os %q", osName)
	}
	cpu = normCPU(parts[1])
	if cpu != "x64" && cpu != "arm64" {
		return "", "", "", fmt.Errorf("unsupported cpu %q", parts[1])
	}
	if len(parts) == 3 {
		libc = parts[2]
		if libc != "glibc" && libc != "musl" {
			return "", "", "", fmt.Errorf("unsupported libc %q", libc)
		}
	} else if osName == "linux" {
		libc = "glibc"
	}
	return osName, cpu, libc, nil
}

func normCPU(arch string) string {
	if arch == "amd64" {
		return "x64"
	}
	return arch
}

func detectLibc() string {
	for _, p := range []string{"/lib/libc.musl-x86_64.so.1", "/lib/libc.musl-aarch64.so.1", "/lib/ld-musl-x86_64.so.1", "/lib/ld-musl-aarch64.so.1"} {
		if _, err := os.Stat(p); err == nil {
			return "musl"
		}
	}
	return "glibc"
}

func defaultHTTPClient() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.Proxy = http.ProxyFromEnvironment
	t.DialContext = (&net.Dialer{Timeout: 8 * time.Second}).DialContext
	t.TLSHandshakeTimeout = 8 * time.Second
	t.ResponseHeaderTimeout = 8 * time.Second
	return &http.Client{Transport: t}
}

func isValidDigest(d string) bool {
	return sha256Digest.MatchString(d) || sha512Digest.MatchString(d)
}

func isSafeRelPath(p string) bool {
	if p == "" {
		return false
	}
	norm := strings.ReplaceAll(p, "\\", "/")
	if strings.HasPrefix(norm, "/") || strings.Contains(norm, ":") {
		return false
	}
	for _, seg := range strings.Split(norm, "/") {
		if seg == ".." {
			return false
		}
	}
	cleaned := path.Clean(norm)
	return cleaned != "." && cleaned != ".." && !strings.HasPrefix(cleaned, "../")
}

func isSafeCommand(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, `/\:`) && !strings.ContainsAny(name, "\r\n\"'$`")
}

func (j *job) record(op string, args ...string) {
	j.plan.Steps = append(j.plan.Steps, Step{Op: op, Args: args})
}

func (j *job) read(rawURL string) (string, error) {
	j.record("read", rawURL)
	u, err := url.Parse(rawURL)
	if err != nil || u.Scheme != "https" {
		return "", fmt.Errorf("read requires HTTPS: %s", rawURL)
	}
	c := *j.client
	var lastLocation string
	c.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if next.URL.Scheme != "https" {
			return fmt.Errorf("redirect requires HTTPS: %s", next.URL)
		}
		lastLocation = next.URL.String()
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	ctx, cancel := context.WithTimeout(j.ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, "GET", rawURL, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("User-Agent", "lminstall")
	resp, err := c.Do(req)
	if err != nil {
		// Propagate HTTPS policy failures instead of hiding them as unreachable.
		if strings.Contains(err.Error(), "requires HTTPS") {
			return "", err
		}
		env, _ := json.Marshal(readEnvelope{OK: false, Status: 0, Location: lastLocation})
		return string(env), nil
	}
	defer resp.Body.Close()
	if lastLocation == "" && resp.Request != nil && resp.Request.URL != nil {
		lastLocation = resp.Request.URL.String()
	}
	if resp.StatusCode != http.StatusOK {
		env, _ := json.Marshal(readEnvelope{OK: false, Status: resp.StatusCode, Location: lastLocation})
		return string(env), nil
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxReadResponseBytes+1))
	if err != nil {
		env, _ := json.Marshal(readEnvelope{OK: false, Status: resp.StatusCode, Location: lastLocation})
		return string(env), nil
	}
	if len(body) > maxReadResponseBytes {
		return "", fmt.Errorf("read response exceeds %d bytes: %s", maxReadResponseBytes, rawURL)
	}
	next := ""
	if m := nextLinkRE.FindStringSubmatch(resp.Header.Get("Link")); m != nil {
		if nu, perr := url.Parse(m[1]); perr == nil && nu.Scheme == "https" {
			next = nu.String()
		}
	}
	env, _ := json.Marshal(readEnvelope{
		OK:       true,
		Status:   resp.StatusCode,
		Body:     string(body),
		Next:     next,
		Location: lastLocation,
	})
	return string(env), nil
}

func (j *job) bind(r *lm.Registry) error {
	reg := func(name string, n int, ret string, fn func(*job, []lm.Value) (lm.Value, error)) error {
		params := make([]string, n)
		for i := range params {
			params[i] = "string"
		}
		return r.Method("Job", name, params, ret, func(self any, args []lm.Value) (lm.Value, error) {
			cur := self.(*job)
			cur.touch()
			if cur.timedOut.Load() {
				return lm.None(), lm.NewHostError("rule timed out")
			}
			return fn(cur, args)
		})
	}
	checks := []error{
		reg("names", 2, "void", func(cur *job, a []lm.Value) (lm.Value, error) {
			cur.plan.Name = a[0].Str
			cur.plan.Summary = a[1].Str
			return lm.None(), nil
		}),
		reg("old_name", 1, "void", func(cur *job, a []lm.Value) (lm.Value, error) {
			cur.plan.OldNames = append(cur.plan.OldNames, a[0].Str)
			return lm.None(), nil
		}),
		reg("os", 0, "string", func(cur *job, _ []lm.Value) (lm.Value, error) {
			return lm.String(cur.osName), nil
		}),
		reg("cpu", 0, "string", func(cur *job, _ []lm.Value) (lm.Value, error) {
			return lm.String(cur.cpu), nil
		}),
		reg("libc", 0, "string", func(cur *job, _ []lm.Value) (lm.Value, error) {
			return lm.String(cur.libc), nil
		}),
		reg("asked", 0, "string", func(cur *job, _ []lm.Value) (lm.Value, error) {
			return lm.String(cur.asked), nil
		}),
		reg("read", 1, "string", func(cur *job, a []lm.Value) (lm.Value, error) {
			out, err := cur.read(a[0].Str)
			if err != nil {
				return lm.None(), lm.NewHostError(err.Error())
			}
			return lm.String(out), nil
		}),
		reg("want", 1, "bool", func(cur *job, a []lm.Value) (lm.Value, error) {
			cur.plan.Version = a[0].Str
			cur.record("want", a[0].Str)
			return lm.Bool(true), nil
		}),
		reg("fetch", 3, "void", func(cur *job, a []lm.Value) (lm.Value, error) {
			rawURL, digest, sizeStr := a[0].Str, a[1].Str, a[2].Str
			u, err := url.Parse(rawURL)
			if err != nil || u.Scheme != "https" {
				return lm.None(), lm.NewHostError("fetch requires HTTPS: " + rawURL)
			}
			if digest != "" {
				if !isValidDigest(digest) {
					return lm.None(), lm.NewHostError("invalid checksum digest: " + digest)
				}
				cur.verified = true
			}
			if sizeStr != "" && sizeStr != "0" {
				sz, err := strconv.ParseInt(sizeStr, 10, 64)
				if err != nil || sz <= 0 || sz > maxDeclaredAssetBytes {
					return lm.None(), lm.NewHostError("invalid fetch size: " + sizeStr)
				}
			}
			cur.fetched = true
			cur.record("fetch", rawURL, digest, sizeStr)
			return lm.None(), nil
		}),
		reg("unpack", 2, "void", func(cur *job, a []lm.Value) (lm.Value, error) {
			entry, digest := a[0].Str, a[1].Str
			if entry != "" && !isSafeRelPath(entry) {
				return lm.None(), lm.NewHostError("unsafe unpack path: " + entry)
			}
			if digest != "" {
				if !isValidDigest(digest) {
					return lm.None(), lm.NewHostError("invalid unpack checksum digest: " + digest)
				}
				cur.verified = true
			}
			cur.record("unpack", entry, digest)
			return lm.None(), nil
		}),
		reg("npm", 1, "void", func(cur *job, a []lm.Value) (lm.Value, error) {
			spec := a[0].Str
			if spec == "" && !cur.fetched {
				return lm.None(), lm.NewHostError("npm with empty spec requires a prior fetch")
			}
			cur.usedNPM = true
			cur.record("npm", spec)
			return lm.None(), nil
		}),
		reg("link", 3, "void", func(cur *job, a []lm.Value) (lm.Value, error) {
			cmd, file, mode := a[0].Str, a[1].Str, a[2].Str
			if !isSafeCommand(cmd) {
				return lm.None(), lm.NewHostError("unsafe link command: " + cmd)
			}
			if !isSafeRelPath(file) {
				return lm.None(), lm.NewHostError("unsafe link target path: " + file)
			}
			if mode != "" && mode != "symlink" && mode != "exec" {
				return lm.None(), lm.NewHostError("invalid link mode: " + mode)
			}
			cur.record("link", cmd, file, mode)
			return lm.None(), nil
		}),
		reg("publish", 0, "void", func(cur *job, _ []lm.Value) (lm.Value, error) {
			if !cur.verified && !cur.usedNPM {
				return lm.None(), lm.NewHostError("refusing to publish without checksum verification")
			}
			cur.record("publish")
			return lm.None(), nil
		}),
		reg("stop", 2, "void", func(cur *job, a []lm.Value) (lm.Value, error) {
			status, msg := a[0].Str, a[1].Str
			if status == "" {
				status = "error"
			}
			cur.stopped = true
			cur.stopStatus = status
			cur.stopMsg = msg
			cur.record("stop", status, msg)
			return lm.None(), errStopped
		}),
	}
	for _, err := range checks {
		if err != nil {
			return err
		}
	}
	return nil
}

// Plan loads the bytecode against schema v0 and executes selected rules in
// dry-run mode (no downloads written, no commands executed).
func Plan(ctx context.Context, opts Options) ([]ProgramPlan, error) {
	bytecode := opts.Bytecode
	if len(bytecode) == 0 {
		bytecode = programs.Bytecode
	}
	schema := opts.Schema
	if len(schema) == 0 {
		schema = programs.SchemaV0
	}
	osName := opts.OS
	if osName == "" {
		osName = runtime.GOOS
	}
	cpu := normCPU(opts.CPU)
	if cpu == "" {
		cpu = normCPU(runtime.GOARCH)
	}
	libc := opts.Libc
	if libc == "" && osName == "linux" {
		libc = detectLibc()
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = defaultHTTPClient()
	}
	idleTimeout := opts.IdleTimeout
	if idleTimeout <= 0 {
		idleTimeout = DefaultIdleTimeout
	}
	onTimeout := opts.OnTimeout
	if onTimeout == nil {
		onTimeout = func(rule string, d time.Duration) {
			fmt.Fprintf(os.Stderr, "lminstall: rule %s made no progress for %s; aborting\n", rule, d)
			os.Exit(1)
		}
	}

	reg := lm.NewRegistryWithoutStd()
	arena := lm.NewCollections()
	for _, err := range []error{
		lm.RegisterString(reg),
		lm.RegisterStdMath(reg),
		lm.RegisterCollections(reg, arena),
		lm.RegisterJSON(reg, arena),
	} {
		if err != nil {
			return nil, err
		}
	}
	var prototype job
	if err := prototype.bind(reg); err != nil {
		return nil, err
	}
	prog, err := lm.Load(bytecode, schema, reg)
	if err != nil {
		return nil, fmt.Errorf("load programs bytecode: %w", err)
	}

	wanted := map[string]bool{}
	for _, f := range opts.Filter {
		wanted[strings.ToLower(f)] = true
	}

	var results []ProgramPlan
	for i, entry := range prog.Entries() {
		name := strings.ToLower(entry.Annotation)
		if len(wanted) > 0 && !wanted[name] {
			continue
		}
		var lastProgress atomic.Int64
		var timedOut atomic.Bool
		lastProgress.Store(time.Now().UnixNano())
		touch := func() { lastProgress.Store(time.Now().UnixNano()) }

		j := &job{
			ctx:      ctx,
			client:   httpClient,
			osName:   osName,
			cpu:      cpu,
			libc:     libc,
			asked:    opts.Asked,
			touch:    touch,
			timedOut: &timedOut,
			plan: ProgramPlan{
				Program: entry.Annotation,
				OS:      osName,
				CPU:     cpu,
				Libc:    libc,
				Status:  "ok",
			},
		}

		done := make(chan error, 1)
		go func(idx int, cur *job) {
			_, callErr := prog.Call(idx, lm.NewContext(), reg, []lm.Value{lm.Object("Job", cur)})
			done <- callErr
		}(i, j)

		tick := idleTimeout / 4
		if tick < 10*time.Millisecond {
			tick = 10 * time.Millisecond
		}
		if tick > time.Second {
			tick = time.Second
		}
		ticker := time.NewTicker(tick)
		var callErr error
	waitLoop:
		for {
			select {
			case callErr = <-done:
				break waitLoop
			case <-ticker.C:
				last := time.Unix(0, lastProgress.Load())
				if time.Since(last) >= idleTimeout {
					timedOut.Store(true)
					ticker.Stop()
					onTimeout(entry.Annotation, idleTimeout)
					return nil, fmt.Errorf("rule %s made no progress for %s", entry.Annotation, idleTimeout)
				}
			case <-ctx.Done():
				timedOut.Store(true)
				ticker.Stop()
				return nil, ctx.Err()
			}
		}
		ticker.Stop()

		if j.stopped {
			j.plan.Status = j.stopStatus
			j.plan.Reason = j.stopMsg
		} else if callErr != nil {
			j.plan.Status = "error"
			j.plan.Reason = callErr.Error()
		}
		results = append(results, j.plan)
	}
	return results, nil
}
