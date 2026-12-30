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
	"runtime/metrics"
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
	maxDeclaredAssetBytes = 1024 * 1024 * 1024 // Claude Code is over 300 MiB
	maxHostCalls          = 500
	maxReads              = 50
	maxArgBytes           = 4096
	maxRuleHeapBytes      = 256 * 1024 * 1024
)

var (
	sha256Digest = regexp.MustCompile(`^sha256:[0-9a-fA-F]{64}$`)
	sha512Digest = regexp.MustCompile(`^sha512:[0-9a-fA-F]{128}$`)
	nextLinkRE   = regexp.MustCompile(`<([^>]+)>;\s*rel="next"`)
	versionText  = regexp.MustCompile(`^v?[0-9][0-9A-Za-z.+_-]{0,63}$`)
	npmSpec      = regexp.MustCompile(`^(?:(?:@[0-9A-Za-z][0-9A-Za-z._-]*/)?[0-9A-Za-z][0-9A-Za-z._-]*@[0-9A-Za-z][0-9A-Za-z.+_-]*|git\+https://github\.com/[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+(?:\.git)?(?:#[A-Za-z0-9_./-]+)?)$`)
	deviceName   = regexp.MustCompile(`(?i)^(?:con|prn|aux|nul|com[0-9]|lpt[0-9])(?:\.|$)`)
	errStopped   = errors.New("rule stopped")
)

// ExecHooks performs real side effects when executing a rule.
// When nil, the driver runs in dry-run plan mode.
type ExecHooks interface {
	Fetch(rawURL, digest string, size int64) error
	Unpack(entry, digest string) error
	NPM(spec string) error
	Link(command, file, mode string) error
	Publish(version string) error
	Cleanup()
}

// Options configures a thin-driver plan or execution run.
type Options struct {
	Bytecode    []byte
	Schema      []byte
	OS          string
	CPU         string
	Libc        string
	Asked       string
	HTTPClient  *http.Client
	IdleTimeout time.Duration
	// OnAbort ends the process: a running rule cannot be stopped from outside.
	OnAbort func(rule, reason string)
	Filter  []string
	Hooks   ExecHooks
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
	hooks      ExecHooks
	busy       atomic.Bool // a real download or installation runs
	plan       ProgramPlan
	verified   bool
	unverified bool // fetched data without a checksum yet
	fetched    bool
	published  bool
	calls      int
	reads      int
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
		// Windows drops trailing dots and spaces, so ".. " would become "..".
		if seg == ".." || (seg != "." && strings.TrimRight(seg, ". ") != seg) || deviceName.MatchString(seg) || strings.ContainsAny(seg, `<>"|?*`) {
			return false
		}
	}
	cleaned := path.Clean(norm)
	return cleaned != "." && cleaned != ".." && !strings.HasPrefix(cleaned, "../")
}

func isSafeCommand(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, `/\:`) && !strings.ContainsAny(name, "\r\n\"'$`")
}

func secureURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Scheme == "https" && u.Host != "" && u.User == nil
}

// admit applies the limits that hold for every operation of a rule.
func (j *job) admit(op string, args []lm.Value) error {
	j.calls++
	if j.calls > maxHostCalls {
		return fmt.Errorf("rule made more than %d calls", maxHostCalls)
	}
	if j.published {
		return fmt.Errorf("%s after publish", op)
	}
	for _, a := range args {
		if len(a.Str) > maxArgBytes {
			return fmt.Errorf("%s: argument exceeds %d bytes", op, maxArgBytes)
		}
		for _, c := range a.Str {
			if c < 0x20 || c == 0x7f {
				return fmt.Errorf("%s: argument has control characters", op)
			}
		}
	}
	return nil
}

// real runs one side effect. It has its own limits (no data for a while fails),
// so the limits of the rule itself do not count while it runs.
func (j *job) real(fn func(ExecHooks) error) error {
	if j.hooks == nil {
		return nil
	}
	j.busy.Store(true)
	defer func() {
		j.touch()
		j.busy.Store(false)
	}()
	if err := fn(j.hooks); err != nil {
		return lm.NewHostError(err.Error())
	}
	return nil
}

func (j *job) record(op string, args ...string) {
	j.plan.Steps = append(j.plan.Steps, Step{Op: op, Args: args})
}

func (j *job) read(rawURL string) (string, error) {
	j.record("read", rawURL)
	if j.reads++; j.reads > maxReads {
		return "", fmt.Errorf("rule read more than %d addresses", maxReads)
	}
	if !secureURL(rawURL) {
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
	// As without rules: a token only raises the API quota and goes to api.github.com alone.
	if req.URL.Host == "api.github.com" {
		for _, name := range []string{"GITHUB_TOKEN", "GH_TOKEN"} {
			if token := os.Getenv(name); token != "" {
				req.Header.Set("Authorization", "Bearer "+token)
				break
			}
		}
	}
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
			if err := cur.admit(name, args); err != nil {
				return lm.None(), lm.NewHostError(err.Error())
			}
			return fn(cur, args)
		})
	}
	checks := []error{
		reg("names", 2, "void", func(cur *job, a []lm.Value) (lm.Value, error) {
			if !strings.EqualFold(a[0].Str, cur.plan.Program) {
				return lm.None(), lm.NewHostError("rule " + cur.plan.Program + " names another program: " + a[0].Str)
			}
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
			if !versionText.MatchString(a[0].Str) || cur.plan.Version != "" {
				return lm.None(), lm.NewHostError("invalid version: " + a[0].Str)
			}
			cur.plan.Version = a[0].Str
			if cur.asked != "" && strings.TrimPrefix(cur.asked, "v") != strings.TrimPrefix(a[0].Str, "v") {
				return lm.None(), lm.NewHostError("version " + cur.asked + " was asked, but the rule selected " + a[0].Str)
			}
			cur.record("want", a[0].Str)
			return lm.Bool(true), nil
		}),
		reg("fetch", 3, "void", func(cur *job, a []lm.Value) (lm.Value, error) {
			rawURL, digest, sizeStr := a[0].Str, a[1].Str, a[2].Str
			if !secureURL(rawURL) {
				return lm.None(), lm.NewHostError("fetch requires HTTPS: " + rawURL)
			}
			if cur.unverified {
				return lm.None(), lm.NewHostError("the file fetched before has no checksum")
			}
			if digest != "" {
				if !isValidDigest(digest) {
					return lm.None(), lm.NewHostError("invalid checksum digest: " + digest)
				}
				cur.verified = true
			} else {
				cur.unverified = true
			}
			var parsedSize int64
			if sizeStr != "" && sizeStr != "0" {
				sz, err := strconv.ParseInt(sizeStr, 10, 64)
				if err != nil || sz <= 0 || sz > maxDeclaredAssetBytes {
					return lm.None(), lm.NewHostError("invalid fetch size: " + sizeStr)
				}
				parsedSize = sz
			}
			if err := cur.real(func(h ExecHooks) error { return h.Fetch(rawURL, digest, parsedSize) }); err != nil {
				return lm.None(), err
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
				cur.verified, cur.unverified = cur.fetched, false
			}
			if err := cur.real(func(h ExecHooks) error { return h.Unpack(entry, digest) }); err != nil {
				return lm.None(), err
			}
			cur.record("unpack", entry, digest)
			return lm.None(), nil
		}),
		reg("npm", 1, "void", func(cur *job, a []lm.Value) (lm.Value, error) {
			spec := a[0].Str
			if spec == "" && !cur.fetched {
				return lm.None(), lm.NewHostError("npm with empty spec requires a prior fetch")
			}
			if spec == "" && cur.unverified {
				return lm.None(), lm.NewHostError("npm refuses a fetched file without checksum")
			}
			if spec != "" && !npmSpec.MatchString(spec) {
				return lm.None(), lm.NewHostError("npm requires NAME@VERSION or GitHub git+https URL: " + spec)
			}
			if err := cur.real(func(h ExecHooks) error { return h.NPM(spec) }); err != nil {
				return lm.None(), err
			}
			cur.usedNPM = cur.usedNPM || spec != ""
			cur.record("npm", spec)
			return lm.None(), nil
		}),
		reg("link", 3, "void", func(cur *job, a []lm.Value) (lm.Value, error) {
			cmd, file, mode := a[0].Str, a[1].Str, a[2].Str
			if !isSafeCommand(cmd) || !strings.EqualFold(cmd, cur.plan.Program) {
				return lm.None(), lm.NewHostError("unsafe link command: " + cmd)
			}
			if !isSafeRelPath(file) {
				return lm.None(), lm.NewHostError("unsafe link target path: " + file)
			}
			if mode != "" && mode != "symlink" && mode != "exec" {
				return lm.None(), lm.NewHostError("invalid link mode: " + mode)
			}
			if err := cur.real(func(h ExecHooks) error { return h.Link(cmd, file, mode) }); err != nil {
				return lm.None(), err
			}
			cur.record("link", cmd, file, mode)
			return lm.None(), nil
		}),
		reg("publish", 0, "void", func(cur *job, _ []lm.Value) (lm.Value, error) {
			if cur.unverified || (!cur.verified && !cur.usedNPM) {
				return lm.None(), lm.NewHostError("refusing to publish without checksum verification")
			}
			if err := cur.real(func(h ExecHooks) error { return h.Publish(cur.plan.Version) }); err != nil {
				return lm.None(), err
			}
			cur.published = true
			cur.record("publish")
			return lm.None(), nil
		}),
		reg("stop", 2, "void", func(cur *job, a []lm.Value) (lm.Value, error) {
			status, msg := a[0].Str, a[1].Str
			if status != "unavailable" {
				status = "error" // a rule cannot stop with success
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
	if bytecode == nil {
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
	onAbort := opts.OnAbort
	if onAbort == nil {
		onAbort = func(rule, reason string) {
			fmt.Fprintf(os.Stderr, "lminstall: rule %s %s; aborting\n", rule, reason)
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
		if strings.Contains(err.Error(), "schema mismatch") {
			return nil, fmt.Errorf("these program rules need another lminstall version: %w", err)
		}
		return nil, fmt.Errorf("load programs bytecode: %w", err)
	}

	wanted := map[string]bool{}
	for _, f := range opts.Filter {
		wanted[strings.ToLower(f)] = true
	}

	known := map[string]bool{}
	for _, entry := range prog.Entries() {
		name := strings.ToLower(entry.Annotation)
		if known[name] {
			return nil, fmt.Errorf("two rules for %s", name)
		}
		known[name] = true
	}
	if len(wanted) > 0 {
		missing := false
		for name := range wanted {
			if !known[name] {
				missing = true
				break
			}
		}
		if missing {
			var aliases map[string]string
			// Only scan the embedded catalog for old_name aliases automatically;
			// arbitrary unvalidated bytecode may contain hostile rules.
			if opts.Bytecode == nil {
				var aerr error
				aliases, aerr = RuleAliases(bytecode, schema, func(reason string) { onAbort("aliases", reason) })
				if aerr != nil {
					return nil, aerr
				}
			}
			resolved := map[string]bool{}
			for name := range wanted {
				if known[name] {
					resolved[name] = true
				} else if target, ok := aliases[name]; ok && known[strings.ToLower(target)] {
					resolved[strings.ToLower(target)] = true
				} else {
					return nil, fmt.Errorf("no rule for %s", name)
				}
			}
			wanted = resolved
		}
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
			hooks:    opts.Hooks,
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
		if tick > 20*time.Millisecond {
			tick = 20 * time.Millisecond // a rule can double a string in no time
		}
		heapLimit := heapBytes() + maxRuleHeapBytes
		ticker := time.NewTicker(tick)
		var callErr error
	waitLoop:
		for {
			select {
			case callErr = <-done:
				break waitLoop
			case <-ticker.C:
				if j.busy.Load() {
					heapLimit = heapBytes() + maxRuleHeapBytes
					continue
				}
				last := time.Unix(0, lastProgress.Load())
				reason := ""
				if time.Since(last) >= idleTimeout {
					reason = "made no progress for " + idleTimeout.String()
				} else if heapBytes() > heapLimit {
					reason = fmt.Sprintf("used more than %d MiB", maxRuleHeapBytes>>20)
				}
				if reason != "" {
					timedOut.Store(true)
					ticker.Stop()
					onAbort(entry.Annotation, reason)
					return nil, fmt.Errorf("rule %s %s", entry.Annotation, reason)
				}
			case <-ctx.Done():
				timedOut.Store(true)
				ticker.Stop()
				return nil, ctx.Err()
			}
		}
		ticker.Stop()

		if opts.Hooks != nil && (j.stopped || callErr != nil || !j.published) {
			opts.Hooks.Cleanup()
		}
		if j.stopped {
			j.plan.Status = j.stopStatus
			j.plan.Reason = j.stopMsg
		} else if callErr != nil {
			j.plan.Status = "error"
			j.plan.Reason = callErr.Error()
		} else if !j.published {
			j.plan.Status = "error"
			j.plan.Reason = "the rule ended without publish"
		}
		results = append(results, j.plan)
	}
	return results, nil
}

func heapBytes() uint64 {
	sample := []metrics.Sample{{Name: "/memory/classes/heap/objects:bytes"}}
	metrics.Read(sample)
	return sample[0].Value.Uint64()
}
