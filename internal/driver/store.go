package driver

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	lm "github.com/lmctl-ai/lmcode-go"
	"github.com/lmctl-ai/lminstall/programs"
)

const (
	DefaultRulesManifestURL = "https://lmctl.com/lminstall/v0/latest.json"
	DefaultRulesTimeout     = 5 * time.Second
	maxRulesManifestBytes   = 8 * 1024
	maxRulesFileBytes       = 4 * 1024 * 1024
	rulesCheckTimeout       = 3 * time.Second
)

var (
	rulesFilePattern = regexp.MustCompile(`^programs-[0-9]+\.dslb$`)
	rulesSHA256Hex   = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
	errNamesChecked  = errors.New("names checked")
)

// RulesManifest describes a published bytecode bundle (latest.json).
// Signing is intentionally omitted in v0; unknown fields are ignored.
type RulesManifest struct {
	Number   int64  `json:"number"`
	File     string `json:"file"`
	SHA256   string `json:"sha256"`
	Size     int64  `json:"size"`
	Date     string `json:"date"`
	Commit   string `json:"commit"`
	Rollback bool   `json:"rollback,omitempty"`
}

// StoreOptions configures fetching and caching rules bytecode.
type StoreOptions struct {
	ManifestURL string
	CacheDir    string
	HTTPClient  *http.Client
	Timeout     time.Duration
	Schema      []byte
	Builtin     []byte
	// OnAbort ends the process when a rule file eats memory while it is checked.
	OnAbort func(reason string)
}

// LoadedRules holds verified bytecode and where it came from.
type LoadedRules struct {
	Bytecode []byte
	Source   string // "remote", "cache", or "builtin"
	Manifest *RulesManifest
	Notice   string
}

func validateRulesManifest(m RulesManifest) error {
	if m.Number <= 0 {
		return fmt.Errorf("invalid rules manifest number %d", m.Number)
	}
	if !rulesFilePattern.MatchString(m.File) {
		return fmt.Errorf("invalid rules manifest file %q", m.File)
	}
	if !rulesSHA256Hex.MatchString(m.SHA256) {
		return fmt.Errorf("invalid rules manifest sha256")
	}
	if m.Size <= 0 || m.Size > maxRulesFileBytes {
		return fmt.Errorf("invalid rules manifest size %d", m.Size)
	}
	return nil
}

// validateRulesBytecode loads the bytecode against schema and confirms every
// rule reports its own name without performing network or disk operations.
func validateRulesBytecode(bytecode, schema []byte, onAbort func(reason string)) error {
	_, err := RuleAliases(bytecode, schema, onAbort)
	return err
}

// RuleAliases validates bytecode under the same timeout and heap limits as
// LoadRules and returns a map of lowercased old_name -> canonical rule name.
func RuleAliases(bytecode, schema []byte, onAbort ...func(reason string)) (map[string]string, error) {
	if len(schema) == 0 {
		schema = programs.SchemaV0
	}
	abortFn := func(string) {}
	if len(onAbort) > 0 && onAbort[0] != nil {
		abortFn = onAbort[0]
	}
	type res struct {
		aliases map[string]string
		err     error
	}
	done := make(chan res, 1)
	limit := heapBytes() + maxRuleHeapBytes
	go func() {
		a, e := checkRulesWithAliases(bytecode, schema)
		done <- res{aliases: a, err: e}
	}()
	tick := time.NewTicker(20 * time.Millisecond)
	defer tick.Stop()
	deadline := time.After(rulesCheckTimeout)
	for {
		select {
		case r := <-done:
			return r.aliases, r.err
		case <-deadline:
			return nil, fmt.Errorf("check took longer than %s", rulesCheckTimeout)
		case <-tick.C:
			if heapBytes() > limit {
				reason := fmt.Sprintf("used more than %d MiB while checked", maxRuleHeapBytes>>20)
				abortFn(reason)
				return nil, errors.New(reason)
			}
		}
	}
}

func checkRulesWithAliases(bytecode, schema []byte) (map[string]string, error) {
	if len(bytecode) == 0 {
		return nil, errors.New("empty rules bytecode")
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
	type probe struct {
		rule     string
		name     string
		oldNames []string
	}
	regMethod := func(name string, n int, ret string, fn func(*probe, []lm.Value) (lm.Value, error)) error {
		params := make([]string, n)
		for i := range params {
			params[i] = "string"
		}
		return reg.Method("Job", name, params, ret, func(self any, args []lm.Value) (lm.Value, error) {
			return fn(self.(*probe), args)
		})
	}
	stopProbe := func(p *probe, _ []lm.Value) (lm.Value, error) {
		if p.name == "" {
			return lm.None(), lm.NewHostError("rule did not call names first")
		}
		return lm.None(), errNamesChecked
	}
	for _, err := range []error{
		regMethod("names", 2, "void", func(p *probe, a []lm.Value) (lm.Value, error) {
			if a[0].Str == "" || !strings.EqualFold(a[0].Str, p.rule) {
				return lm.None(), lm.NewHostError("rule " + p.rule + " names another program: " + a[0].Str)
			}
			p.name = a[0].Str
			return lm.None(), nil
		}),
		regMethod("old_name", 1, "void", func(p *probe, a []lm.Value) (lm.Value, error) {
			if p.name == "" {
				return lm.None(), lm.NewHostError("rule did not call names first")
			}
			if a[0].Str != "" {
				p.oldNames = append(p.oldNames, a[0].Str)
			}
			return lm.None(), nil
		}),
		regMethod("os", 0, "string", func(*probe, []lm.Value) (lm.Value, error) { return lm.String("linux"), nil }),
		regMethod("cpu", 0, "string", func(*probe, []lm.Value) (lm.Value, error) { return lm.String("x64"), nil }),
		regMethod("libc", 0, "string", func(*probe, []lm.Value) (lm.Value, error) { return lm.String("glibc"), nil }),
		regMethod("asked", 0, "string", func(*probe, []lm.Value) (lm.Value, error) { return lm.String(""), nil }),
		regMethod("read", 1, "string", stopProbe),
		regMethod("want", 1, "bool", stopProbe),
		regMethod("fetch", 3, "void", stopProbe),
		regMethod("unpack", 2, "void", stopProbe),
		regMethod("npm", 1, "void", stopProbe),
		regMethod("link", 3, "void", stopProbe),
		regMethod("publish", 0, "void", stopProbe),
		regMethod("stop", 2, "void", stopProbe),
	} {
		if err != nil {
			return nil, err
		}
	}
	prog, err := lm.Load(bytecode, schema, reg)
	if err != nil {
		return nil, err
	}
	entries := prog.Entries()
	if len(entries) == 0 {
		return nil, errors.New("rules bytecode contains no programs")
	}
	seen := map[string]bool{}
	aliases := map[string]string{}
	for i, e := range entries {
		key := strings.ToLower(e.Annotation)
		if seen[key] {
			return nil, fmt.Errorf("duplicate rule %s", e.Annotation)
		}
		seen[key] = true
		p := &probe{rule: e.Annotation}
		_, err := prog.Call(i, lm.NewContext(), reg, []lm.Value{lm.Object("Job", p)})
		if p.name == "" {
			if err != nil {
				return nil, fmt.Errorf("rule %s failed validation: %w", e.Annotation, err)
			}
			return nil, fmt.Errorf("rule %s did not declare names", e.Annotation)
		}
		for _, old := range p.oldNames {
			aliases[strings.ToLower(old)] = e.Annotation
		}
	}
	return aliases, nil
}

func readCachedRules(cacheDir string, schema []byte, onAbort func(string)) (RulesManifest, []byte, error) {
	var m RulesManifest
	if cacheDir == "" {
		return m, nil, os.ErrNotExist
	}
	mb, err := os.ReadFile(filepath.Join(cacheDir, "latest.json"))
	if err != nil {
		return m, nil, err
	}
	if err = json.Unmarshal(mb, &m); err != nil {
		return m, nil, err
	}
	if err = validateRulesManifest(m); err != nil {
		return m, nil, err
	}
	bc, err := os.ReadFile(filepath.Join(cacheDir, m.File))
	if err != nil {
		return m, nil, err
	}
	if int64(len(bc)) != m.Size {
		return m, nil, errors.New("cached rules size mismatch")
	}
	sum := sha256.Sum256(bc)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), m.SHA256) {
		return m, nil, errors.New("cached rules checksum mismatch")
	}
	if err = validateRulesBytecode(bc, schema, onAbort); err != nil {
		return m, nil, err
	}
	return m, bc, nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".tmp-")
	if err != nil {
		return err
	}
	name := f.Name()
	defer os.Remove(name)
	if _, err = f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err = f.Chmod(perm); err != nil {
		f.Close()
		return err
	}
	if err = f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err = f.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

func saveCachedRules(cacheDir string, manifest RulesManifest, bytecode []byte, previous string) error {
	if cacheDir == "" {
		return nil
	}
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return err
	}
	mb, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	// The numbered file first and the manifest that names it last: whenever this
	// stops, the manifest on disk still belongs to a complete file.
	if err = writeFileAtomic(filepath.Join(cacheDir, manifest.File), bytecode, 0o600); err != nil {
		return err
	}
	if err = writeFileAtomic(filepath.Join(cacheDir, "latest.json"), mb, 0o600); err != nil {
		return err
	}
	// The previous file stays: another run may just have read its manifest.
	if entries, err := os.ReadDir(cacheDir); err == nil {
		for _, e := range entries {
			if n := e.Name(); rulesFilePattern.MatchString(n) && n != manifest.File && n != previous {
				os.Remove(filepath.Join(cacheDir, n))
			}
		}
	}
	return nil
}

func fetchHTTPSBytes(ctx context.Context, httpClient *http.Client, rawURL string, maxBytes int64, timeout time.Duration) ([]byte, error) {
	if !secureURL(rawURL) {
		return nil, fmt.Errorf("rules download requires HTTPS: %s", rawURL)
	}
	rctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(rctx, "GET", rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", "lminstall")
	c := *httpClient
	c.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if !secureURL(next.URL.String()) {
			return fmt.Errorf("redirect requires HTTPS: %s", next.URL)
		}
		// Nothing but this host vouches for the rules.
		if !strings.EqualFold(next.URL.Host, req.URL.Host) {
			return fmt.Errorf("redirect to another host: %s", next.URL.Host)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("GET %s: %s", rawURL, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(body)) > maxBytes {
		return nil, fmt.Errorf("response exceeds %d bytes: %s", maxBytes, rawURL)
	}
	return body, nil
}

// LoadRules resolves bytecode in order: remote HTTPS manifest -> last good cached copy -> built-in copy.
// A lower manifest number is refused unless rollback is explicitly true.
func LoadRules(ctx context.Context, opts StoreOptions) (LoadedRules, error) {
	manifestURL := opts.ManifestURL
	if manifestURL == "" {
		manifestURL = DefaultRulesManifestURL
	}
	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = defaultHTTPClient()
	}
	timeout := opts.Timeout
	if timeout <= 0 {
		timeout = DefaultRulesTimeout
	}
	schema := opts.Schema
	if len(schema) == 0 {
		schema = programs.SchemaV0
	}
	builtin := opts.Builtin
	if len(builtin) == 0 {
		builtin = programs.Bytecode
	}

	onAbort := opts.OnAbort
	if onAbort == nil {
		onAbort = func(reason string) {
			fmt.Fprintf(os.Stderr, "lminstall: rules %s; aborting\n", reason)
			os.Exit(1)
		}
	}

	cachedMeta, cachedBC, cacheErr := readCachedRules(opts.CacheDir, schema, onAbort)
	hasCache := cacheErr == nil

	fallback := func(reason string) (LoadedRules, error) {
		if hasCache {
			m := cachedMeta
			return LoadedRules{
				Bytecode: cachedBC,
				Source:   "cache",
				Manifest: &m,
				Notice:   fmt.Sprintf("using cached rules #%d (%s)", m.Number, reason),
			}, nil
		}
		if err := validateRulesBytecode(builtin, schema, onAbort); err != nil {
			return LoadedRules{}, fmt.Errorf("built-in rules invalid: %w", err)
		}
		return LoadedRules{
			Bytecode: builtin,
			Source:   "builtin",
			Notice:   fmt.Sprintf("using built-in rules (%s)", reason),
		}, nil
	}

	manifestBytes, err := fetchHTTPSBytes(ctx, httpClient, manifestURL, maxRulesManifestBytes, timeout)
	if err != nil {
		return fallback("remote unavailable: " + err.Error())
	}
	var meta RulesManifest
	if err = json.Unmarshal(manifestBytes, &meta); err != nil {
		return fallback("invalid remote manifest: " + err.Error())
	}
	if err = validateRulesManifest(meta); err != nil {
		return fallback("invalid remote manifest: " + err.Error())
	}
	if hasCache {
		if meta.Number < cachedMeta.Number && !meta.Rollback {
			return fallback(fmt.Sprintf("refused older rules #%d (have #%d) without rollback mark", meta.Number, cachedMeta.Number))
		}
		if meta.Number == cachedMeta.Number {
			if !strings.EqualFold(meta.SHA256, cachedMeta.SHA256) {
				return fallback(fmt.Sprintf("refused changed checksum for rules #%d", meta.Number))
			}
			m := cachedMeta
			return LoadedRules{Bytecode: cachedBC, Source: "cache", Manifest: &m}, nil
		}
	}

	// A file that had to end the process once is not tried again.
	refused := ""
	if opts.CacheDir != "" {
		refused = filepath.Join(opts.CacheDir, "refused")
		if b, err := os.ReadFile(refused); err == nil && strings.EqualFold(string(b), meta.SHA256) {
			return fallback("refused " + meta.File + ": it used too much memory before")
		}
	}

	baseURL, err := url.Parse(manifestURL)
	if err != nil {
		return fallback("invalid manifest URL: " + err.Error())
	}
	fileRef, err := url.Parse(meta.File)
	if err != nil {
		return fallback("invalid file reference: " + err.Error())
	}
	fileURL := baseURL.ResolveReference(fileRef).String()
	bc, err := fetchHTTPSBytes(ctx, httpClient, fileURL, meta.Size, timeout)
	if err != nil {
		return fallback("failed to fetch " + meta.File + ": " + err.Error())
	}
	if int64(len(bc)) != meta.Size {
		return fallback(fmt.Sprintf("size mismatch for %s", meta.File))
	}
	sum := sha256.Sum256(bc)
	if !strings.EqualFold(hex.EncodeToString(sum[:]), meta.SHA256) {
		return fallback(fmt.Sprintf("checksum mismatch for %s", meta.File))
	}
	if err = validateRulesBytecode(bc, schema, func(reason string) {
		if refused != "" && os.MkdirAll(opts.CacheDir, 0o700) == nil {
			_ = writeFileAtomic(refused, []byte(meta.SHA256), 0o600)
		}
		onAbort(meta.File + " " + reason + ", the next run does without it")
	}); err != nil {
		return fallback(fmt.Sprintf("invalid bytecode %s: %v", meta.File, err))
	}
	m := meta
	notice := ""
	previous := ""
	if hasCache {
		previous = cachedMeta.File
	}
	if hasCache && meta.Number < cachedMeta.Number && meta.Rollback {
		notice = fmt.Sprintf("rolled back rules #%d -> #%d", cachedMeta.Number, meta.Number)
	}
	if err = saveCachedRules(opts.CacheDir, meta, bc, previous); err != nil {
		notice = strings.TrimPrefix(notice+"; rules could not be saved: "+err.Error(), "; ")
	}
	return LoadedRules{Bytecode: bc, Source: "remote", Manifest: &m, Notice: notice}, nil
}
