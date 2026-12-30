package install

import (
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/lmctl-ai/lminstall/internal/driver"
)

// RuleOptions configures rule-driven install/upgrade (behind the hidden switch).
type RuleOptions struct {
	Bytecode   []byte
	RulesURL   string
	HTTPClient *http.Client
	Asked      string
}

var ruleProgram = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

type ruleHooks struct {
	ctx        context.Context
	m          *Manager
	dir        string
	id         string
	channel    string
	stage      string
	archive    string
	npmStage   string
	binRel     string
	binDirRel  string
	isBareFile bool
	linkCmd    string
	linkFile   string
	linkMode   string
	verified   string
	keepStage  bool
	result     Result
	publishErr error
	npmName    string // of the package in a fetched file
	npmVersion string
	keptNPM    string // what the newer installation, which stays, reports
}

func (h *ruleHooks) Cleanup() {
	if h.archive != "" {
		os.Remove(h.archive)
		h.archive = ""
	}
	if h.stage != "" && !h.keepStage {
		os.RemoveAll(h.stage)
		h.stage = ""
	}
	if h.npmStage != "" && !h.keepStage {
		os.RemoveAll(h.npmStage)
		h.npmStage = ""
	}
}

func (h *ruleHooks) Fetch(rawURL, digest string, size int64) error {
	if h.stage != "" {
		return errors.New("a rule can fetch one file")
	}
	stage, err := os.MkdirTemp(h.dir, "payload-stage-")
	if err != nil {
		return err
	}
	h.stage = stage
	name := "payload"
	if strings.Contains(rawURL, ".tar.gz") {
		name += ".tar.gz"
	} else if strings.Contains(rawURL, ".zip") {
		name += ".zip"
	}
	dest := filepath.Join(stage, name)
	if err = download(h.ctx, rawURL, dest, digest); err != nil {
		return err
	}
	if size > 0 {
		st, statErr := os.Stat(dest)
		if statErr != nil || st.Size() != size {
			os.Remove(dest)
			return fmt.Errorf("size mismatch for %s: expected %d bytes", rawURL, size)
		}
	}
	h.archive = dest
	return nil
}

func verifyFileDigest(path, digest string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var hasher hash.Hash
	var want string
	switch {
	case strings.HasPrefix(digest, "sha512:"):
		hasher = sha512.New()
		want = strings.TrimPrefix(digest, "sha512:")
	case strings.HasPrefix(digest, "sha256:"):
		hasher = sha256.New()
		want = strings.TrimPrefix(digest, "sha256:")
	default:
		return fmt.Errorf("unsupported digest %q", digest)
	}
	if _, err = io.Copy(hasher, f); err != nil {
		return err
	}
	if !strings.EqualFold(hex.EncodeToString(hasher.Sum(nil)), want) {
		return fmt.Errorf("checksum mismatch for %s", filepath.Base(path))
	}
	return nil
}

func (h *ruleHooks) Unpack(entry, digest string) error {
	if h.archive == "" || h.stage == "" {
		return errors.New("unpack requires a prior fetch")
	}
	targetDir := filepath.Join(h.stage, "unpacked")
	isArchive := strings.HasSuffix(h.archive, ".tar.gz") || strings.HasSuffix(h.archive, ".zip")
	var binPath string
	if isArchive {
		if err := extractArchive(h.archive, targetDir); err != nil {
			return err
		}
		os.Remove(h.archive)
		h.archive = ""
		if entry != "" {
			exact, err := relative(targetDir, entry)
			if err == nil {
				if st, statErr := os.Stat(exact); statErr == nil && !st.IsDir() {
					binPath = exact
				}
			}
			if binPath == "" {
				var matches []string
				base := filepath.Base(entry)
				err = filepath.WalkDir(targetDir, func(p string, d os.DirEntry, werr error) error {
					if werr != nil {
						return werr
					}
					if !d.IsDir() && d.Name() == base {
						matches = append(matches, p)
					}
					return nil
				})
				if err != nil {
					return err
				}
				if len(matches) != 1 {
					return fmt.Errorf("release bundle must contain one %s, found %d", base, len(matches))
				}
				binPath = matches[0]
			}
		}
	} else {
		binPath = h.archive
		h.archive = ""
		h.isBareFile = true
		if entry != "" {
			named := filepath.Join(h.stage, filepath.Base(entry))
			if named != binPath {
				if err := os.Rename(binPath, named); err != nil {
					return err
				}
				binPath = named
			}
		}
	}
	if binPath != "" {
		if digest != "" {
			if err := verifyFileDigest(binPath, digest); err != nil {
				return err
			}
		}
		if err := os.Chmod(binPath, 0o755); err != nil {
			return err
		}
		rel, err := filepath.Rel(h.dir, binPath)
		if err != nil {
			return err
		}
		h.binRel = filepath.ToSlash(rel)
		h.binDirRel = "bin"
	}
	h.channel = "release"
	return nil
}

func (h *ruleHooks) NPM(spec string) error {
	if h.npmStage != "" {
		return errors.New("a rule can install one npm package")
	}
	stage, err := os.MkdirTemp(h.dir, "npm-stage-")
	if err != nil {
		return err
	}
	h.npmStage = stage
	npm := newNPMClient(h.m, h.m.Log)
	var root *npmNode
	h.channel = "npm"
	if at := strings.LastIndex(spec, "@"); at > 0 && h.keepNewerNPM(spec[:at], spec[at+1:]) {
		return nil
	}
	if spec == "" {
		if h.archive == "" {
			return errors.New("npm with empty spec requires a prior fetch")
		}
		expectedName := ""
		if p, perr := h.m.Manifest.Provider(h.id); perr == nil {
			pkg := p.Recipe(h.m.OS).Package
			if at := strings.LastIndex(pkg, "@"); at > 0 {
				expectedName = pkg[:at]
			}
		}
		root, err = npm.installLocalTarball(h.ctx, stage, h.archive, expectedName, "", h.m.OS)
		os.Remove(h.archive)
		h.archive = ""
		if err == nil {
			h.npmName, h.npmVersion = root.name, root.ver.Version
		}
	} else {
		root, err = npm.installInto(h.ctx, stage, spec, h.m.OS)
	}
	if err != nil {
		return err
	}
	return linkBins(stage, h.m.OS, root)
}

// keepNewerNPM keeps a working installation that is newer than the selected
// version: the two sources of a release-backed package can disagree on "latest".
func (h *ruleHooks) keepNewerNPM(name, selected string) bool {
	p, err := h.m.Manifest.Provider(h.id)
	if err != nil {
		return false
	}
	r := p.Recipe(h.m.OS)
	if r.Channel != "npm" || r.Repository == "" {
		return false
	}
	older := refuseOlder(selected, installedNPMVersion(filepath.Join(h.dir, "npm"), h.m.OS, name))
	if older == nil {
		return false
	}
	version, err := h.m.verify(h.ctx, p, r, filepath.ToSlash(h.m.expand(r.Bin, h.dir)))
	if err != nil {
		return false // the newer one does not run: an older one is a repair
	}
	if h.m.Log != nil {
		fmt.Fprintf(h.m.Log, "lminstall: %v; keeping it\n", older)
	}
	h.keptNPM = version
	return true
}

func (h *ruleHooks) Link(command, file, mode string) error {
	h.linkCmd = command
	h.linkFile = file
	h.linkMode = mode
	return nil
}

func (h *ruleHooks) Publish(version string) error {
	cmd := h.linkCmd
	if cmd == "" {
		cmd = h.id
	}
	if h.channel == "npm" {
		if h.npmStage == "" {
			return errors.New("npm publish requires a staged npm install")
		}
		bin := "npm/bin/" + cmd
		binDir := "npm/bin"
		if h.m.OS == "windows" {
			bin = "npm/" + cmd + ".cmd"
			binDir = "npm"
		}
		staged := filepath.ToSlash(filepath.Join(filepath.Base(h.npmStage), strings.TrimPrefix(bin, "npm/")))
		r := Recipe{Channel: "npm", Bin: bin, BinDir: binDir, Env: h.m.recipeEnv(h.id)}
		p := Provider{ID: h.id, Binary: cmd, Recipes: map[string]Recipe{h.m.OS: r}}
		if existing, err := h.m.Manifest.Provider(h.id); err == nil {
			p.LaunchConfig = existing.LaunchConfig
			p.Source = existing.Source
		}
		if h.npmVersion != "" && h.npmVersion != version {
			return fmt.Errorf("release tarball version mismatch: manifest %s, package.json %s", version, h.npmVersion)
		}
		if h.keptNPM != "" || (h.npmName != "" && h.keepNewerNPM(h.npmName, version)) {
			h.binRel, h.binDirRel, h.verified = bin, binDir, h.keptNPM
			return h.writeReceipt(p)
		}
		if h.m.OS == "windows" {
			if err := h.m.checkNPMLauncher(p, staged); err != nil {
				return err
			}
		}
		ver, err := h.m.verify(h.ctx, p, r, staged)
		if err != nil {
			return err
		}
		final := filepath.Join(h.dir, "npm")
		if err = replaceDir(h.npmStage, final); err != nil {
			return err
		}
		h.npmStage = ""
		if h.m.OS == "windows" {
			if err := h.m.checkNPMLauncher(p, bin); err != nil {
				return err
			}
		}
		h.binRel = bin
		h.binDirRel = binDir
		h.verified = ver
		h.keepStage = true
		return h.writeReceipt(p)
	}
	if h.binRel == "" {
		return errors.New("publish requires an unpacked executable")
	}
	if h.isBareFile && h.linkFile != "" {
		curPath := filepath.Join(h.dir, filepath.FromSlash(h.binRel))
		named := filepath.Join(h.stage, filepath.Base(h.linkFile))
		if named != curPath {
			if err := os.Rename(curPath, named); err != nil {
				return err
			}
			rel, err := filepath.Rel(h.dir, named)
			if err != nil {
				return err
			}
			h.binRel = filepath.ToSlash(rel)
		}
	}
	r := Recipe{Channel: "release", Bin: h.binRel, BinDir: "bin", Launcher: h.linkMode, Env: h.m.recipeEnv(h.id)}
	p := Provider{ID: h.id, Binary: cmd, Recipes: map[string]Recipe{h.m.OS: r}}
	existing, hasExisting := h.m.Manifest.Provider(h.id)
	existingChannel := ""
	if hasExisting == nil {
		p.Source = existing.Source
		existingChannel = existing.Recipe(h.m.OS).Channel
	}
	cleanVer := strings.TrimPrefix(version, "v")
	ver, err := h.m.verifiedVersion(h.ctx, p, r, h.binRel, cleanVer)
	if err != nil {
		return err
	}
	switch existingChannel {
	case "claude":
		exe := cmd
		if h.m.OS == "windows" {
			exe += ".exe"
		}
		finalRel := filepath.ToSlash(filepath.Join("versions", cleanVer, exe))
		dest, err := relative(h.dir, finalRel)
		if err != nil {
			return err
		}
		if err = os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
			return err
		}
		if err = copyExecutable(filepath.Join(h.dir, filepath.FromSlash(h.binRel)), dest); err != nil {
			return err
		}
		h.binRel = finalRel
		h.channel = "claude"
		r.Channel = "claude"
		r.Bin = finalRel
		p.Recipes[h.m.OS] = r
		if err = h.m.publishLauncher(p, finalRel); err != nil {
			return err
		}
		h.verified = ver
		return h.writeReceipt(p)
	case "update-manifest":
		exe := cmd
		if h.m.OS == "windows" {
			exe += ".exe"
		}
		finalRel := filepath.ToSlash(filepath.Join("bin", exe))
		dest, err := relative(h.dir, finalRel)
		if err != nil {
			return err
		}
		if err = os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
			return err
		}
		if err = copyExecutable(filepath.Join(h.dir, filepath.FromSlash(h.binRel)), dest); err != nil {
			return err
		}
		h.binRel = finalRel
		h.channel = "update-manifest"
		r.Channel = "update-manifest"
		r.Bin = finalRel
		p.Recipes[h.m.OS] = r
		h.verified = ver
		return h.writeReceipt(p)
	case "kimi", "muse":
		exe := cmd
		if existing.Binary != "" {
			exe = existing.Binary
		}
		if h.m.OS == "windows" && !strings.HasSuffix(exe, ".exe") {
			exe += ".exe"
		}
		finalRel := filepath.ToSlash(filepath.Join("bin", exe))
		dest, err := relative(h.dir, finalRel)
		if err != nil {
			return err
		}
		if err = os.MkdirAll(filepath.Dir(dest), 0o700); err != nil {
			return err
		}
		if _, statErr := os.Stat(dest); statErr == nil && existingChannel == "kimi" {
			if err = copyExecutable(dest, dest+".bak"); err != nil {
				return err
			}
		}
		if err = copyExecutable(filepath.Join(h.dir, filepath.FromSlash(h.binRel)), dest); err != nil {
			return err
		}
		if existingChannel == "kimi" {
			region := filepath.Join(h.dir, "home", ".kimi-code", "region")
			if err = os.MkdirAll(filepath.Dir(region), 0o700); err != nil {
				return err
			}
			f, openErr := os.OpenFile(region, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
			if openErr == nil {
				_, openErr = f.WriteString("mainland-cn\n")
				f.Close()
				if openErr != nil {
					return openErr
				}
			} else if !os.IsExist(openErr) {
				return openErr
			}
		}
		h.binRel = finalRel
		h.channel = existingChannel
		r.Channel = existingChannel
		r.Bin = finalRel
		p.Recipes[h.m.OS] = r
		h.verified = ver
		return h.writeReceipt(p)
	default:
		if hasExisting == nil && existing.Binary != "" {
			p.Binary = existing.Binary
		}
		if err = h.m.publishLauncher(p, h.binRel); err != nil {
			return err
		}
		h.verified = ver
		h.keepStage = true
		return h.writeReceipt(p)
	}
}

// removeUnused removes a new program directory in which nothing was installed:
// it would look like a started installation.
func removeUnused(dir string) {
	entries, err := os.ReadDir(dir)
	for _, e := range entries {
		if n := e.Name(); n != ".lminstall-owner" && (n != "bin" && n != "home" || os.Remove(filepath.Join(dir, n)) != nil) {
			return
		}
	}
	if err == nil && os.Remove(filepath.Join(dir, ".lminstall-owner")) == nil {
		os.Remove(dir)
	}
}

// replaceDir puts stage at final. The previous directory is only removed after
// that, so a failure keeps it and a crash can lose it only between two renames.
func replaceDir(stage, final string) error {
	old := stage + "-old"
	moved := false
	if err := os.Rename(final, old); err == nil {
		moved = true
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.Rename(stage, final); err != nil {
		if moved {
			err = errors.Join(err, os.Rename(old, final))
		}
		return err
	}
	if moved {
		os.RemoveAll(old) // what a running program still holds goes with the next run
	}
	return nil
}

func (h *ruleHooks) writeReceipt(p Provider) error {
	rec := receipt{
		Provider: h.id,
		Bin:      h.binRel,
		BinDir:   h.binDirRel,
		Version:  h.verified,
		Channel:  h.channel,
	}
	b, _ := json.MarshalIndent(rec, "", "  ")
	if err := os.WriteFile(filepath.Join(h.dir, "receipt.json"), b, 0o600); err != nil {
		return err
	}
	h.result.Provider = h.id
	h.result.State = "installed"
	h.result.Version = h.verified
	h.result.Channel = h.channel
	h.result.Source = p.Source
	h.result.Binary, _ = relative(h.dir, h.binRel)
	h.result.BinDir, _ = relative(h.dir, h.binDirRel)
	return nil
}

// recipeEnv keeps the environment the catalog runs a program in: some must not
// see the home directory of the person while their version is checked.
func (m *Manager) recipeEnv(id string) map[string]string {
	if p, err := m.Manifest.Provider(id); err == nil {
		return p.Recipe(m.OS).Env
	}
	return nil
}

// RuleStatus reports a program installed from a rule, from its receipt alone:
// a program that only the rules know has no catalog entry.
func (m *Manager) RuleStatus(ctx context.Context, id string) (Result, error) {
	id = strings.ToLower(id)
	res := Result{Provider: id, State: "absent"}
	if !ruleProgram.MatchString(id) {
		return res, fmt.Errorf("invalid program name %q", id)
	}
	dir := m.dir(id)
	if _, err := os.Lstat(dir); errors.Is(err, os.ErrNotExist) {
		return res, nil
	}
	if err := owned(dir, id); err != nil {
		res.State, res.Reason = "unmanaged", err.Error()
		return res, nil
	}
	b, err := os.ReadFile(filepath.Join(dir, "receipt.json"))
	var rec receipt
	if err != nil || json.Unmarshal(b, &rec) != nil || rec.Provider != id {
		res.State, res.Reason = "incomplete", "installation has not finished; run lminstall install "+id
		return res, nil
	}
	res.Channel = rec.Channel
	r := Recipe{Channel: rec.Channel, Bin: rec.Bin, BinDir: rec.BinDir, Env: m.recipeEnv(id)}
	p := Provider{ID: id, Binary: id}
	if existing, err := m.Manifest.Provider(id); err == nil {
		if existing.Binary != "" {
			p.Binary = existing.Binary // the command can have another name than the program
		}
		p.LaunchConfig, res.Source = existing.LaunchConfig, existing.Source
		wantCh := existing.Recipe(m.OS).Channel
		if (wantCh == "kimi" || wantCh == "muse" || wantCh == "hermes" || wantCh == "claude") && rec.Channel != wantCh {
			res.State, res.Reason = "incomplete", "installation method changed; run lminstall install "+id+" to use the official native method"
			return res, nil
		}
	}
	if info, e := os.Lstat(filepath.Join(dir, "bin", p.Binary)); e == nil && info.Mode().IsRegular() {
		r.Launcher = "exec"
	}
	p.Recipes = map[string]Recipe{m.OS: r}
	version, err := m.verify(ctx, p, r, rec.Bin)
	if err == nil && usesLauncher(r.Channel) {
		err = m.checkLauncher(p, rec.Bin)
	} else if err == nil && r.Channel == "npm" && m.OS == "windows" {
		err = m.checkNPMLauncher(p, rec.Bin)
	}
	if err != nil {
		res.State, res.Reason = "broken", err.Error()
		return res, nil
	}
	res.State, res.Version = "installed", version
	res.Binary, _ = relative(dir, rec.Bin)
	res.BinDir, _ = relative(dir, rec.BinDir)
	return res, nil
}

// ApplyRule installs, upgrades or uninstalls one provider using the thin bytecode driver.
// Existing Manager.Apply remains the default unless explicitly opted in.
func (m *Manager) ApplyRule(ctx context.Context, op, id string, opts RuleOptions) (Result, error) {
	id = strings.ToLower(id)
	res := Result{Provider: id, State: "absent"}
	if op != "install" && op != "upgrade" && op != "uninstall" {
		return res, fmt.Errorf("rule mode supports install, upgrade or uninstall, got %q", op)
	}
	if !ruleProgram.MatchString(id) {
		return res, fmt.Errorf("invalid program name %q", id)
	}
	if m.Arch != "amd64" && m.Arch != "arm64" {
		return res, fmt.Errorf("unsupported architecture %s", m.Arch)
	}
	bytecode := opts.Bytecode
	if bytecode == nil {
		loaded, loadErr := driver.LoadRules(ctx, driver.StoreOptions{
			ManifestURL: opts.RulesURL,
			CacheDir:    filepath.Join(m.Root, "rules"),
			HTTPClient:  opts.HTTPClient,
			OnAbort: func(reason string) {
				fmt.Fprintf(os.Stderr, "lminstall: %s; aborting\n", reason)
				os.Exit(1)
			},
		})
		if loadErr != nil {
			return res, loadErr
		}
		if loaded.Notice != "" && m.Log != nil {
			fmt.Fprintf(m.Log, "lminstall: %s\n", loaded.Notice)
		}
		bytecode = loaded.Bytecode
	}
	// Resolve old_name aliases (e.g. tuiauto -> lmtui), except when
	// uninstalling an existing legacy directory of the old name.
	if aliases, aerr := driver.RuleAliases(bytecode, nil, func(reason string) {
		fmt.Fprintf(os.Stderr, "lminstall: %s; aborting\n", reason)
		os.Exit(1)
	}); aerr == nil {
		if canonical, ok := aliases[id]; ok {
			keepLegacy := false
			if op == "uninstall" {
				if _, statErr := os.Lstat(m.dir(id)); statErr == nil {
					keepLegacy = true
				}
			}
			if !keepLegacy {
				id = strings.ToLower(canonical)
				res.Provider = id
			}
		}
	}
	if !ruleProgram.MatchString(id) {
		return res, fmt.Errorf("invalid program name %q", id)
	}
	if err := os.MkdirAll(filepath.Join(m.Root, "locks"), 0o700); err != nil {
		return res, err
	}
	lock := filepath.Join(m.Root, "locks", id+".lock")
	f, err := os.OpenFile(lock, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return res, fmt.Errorf("%s is busy: %s (remove only after its installer process has exited)", id, lock)
	}
	info, _ := f.Stat()
	fmt.Fprintln(f, strconv.Itoa(os.Getpid()))
	f.Close()
	unlock := func() {
		if now, e := os.Stat(lock); e == nil && os.SameFile(info, now) {
			os.Remove(lock)
		}
	}
	defer unlock()
	// The process ends inside a rule that cannot be stopped: free what it holds.
	abort := func(cleanup func(), reason string) {
		cleanup()
		unlock()
		fmt.Fprintf(os.Stderr, "lminstall: %s; aborting\n", reason)
		os.Exit(1)
	}

	dir := m.dir(id)
	_, err = os.Lstat(dir)
	created := errors.Is(err, os.ErrNotExist)
	if created {
		if op == "uninstall" {
			return res, nil
		}
		if err = os.MkdirAll(dir, 0o700); err != nil {
			return res, err
		}
		if err = os.WriteFile(filepath.Join(dir, ".lminstall-owner"), []byte(id+"\n"), 0o600); err != nil {
			return res, err
		}
	} else if err != nil {
		return res, err
	} else if err = owned(dir, id); err != nil {
		return res, err
	}

	if op == "uninstall" {
		if err = removeOwned(dir, id, removeManaged); err != nil {
			res.State, res.Reason = "incomplete", err.Error()
		}
		return res, err
	}
	if op == "install" {
		if current, e := m.RuleStatus(ctx, id); e == nil && current.State == "installed" {
			return current, nil
		}
	}
	// Left by a run that was killed; nothing refers to these.
	if stale, e := filepath.Glob(filepath.Join(dir, "npm-stage-*")); e == nil {
		for _, name := range stale {
			// Killed between the two renames: put the previous installation back.
			if strings.HasSuffix(name, "-old") && os.Rename(name, filepath.Join(dir, "npm")) == nil {
				continue
			}
			os.RemoveAll(name)
		}
	}

	for _, sub := range []string{"bin", "home"} {
		if err = os.MkdirAll(filepath.Join(dir, sub), 0o700); err != nil {
			return res, err
		}
	}

	cpu := m.Arch
	if cpu == "amd64" {
		cpu = "x64"
	}
	libc := ""
	if m.OS == "linux" {
		libc = "glibc"
		if m.OS == hostOS() && muslHost() {
			libc = "musl"
		}
	}

	httpClient := opts.HTTPClient
	if httpClient == nil {
		httpClient = client
	}
	hooks := &ruleHooks{ctx: ctx, m: m, dir: dir, id: id, result: res}
	defer hooks.Cleanup()

	plans, err := driver.Plan(ctx, driver.Options{
		Bytecode:   bytecode,
		OS:         m.OS,
		CPU:        cpu,
		Libc:       libc,
		Asked:      opts.Asked,
		HTTPClient: httpClient,
		Filter:     []string{id},
		Hooks:      hooks,
		OnAbort:    func(rule, reason string) { abort(hooks.Cleanup, "rule "+rule+" "+reason) },
	})
	if err != nil {
		res.State = "incomplete"
		res.Reason = err.Error()
		if created {
			removeUnused(dir)
		}
		return res, err
	}
	if len(plans) != 1 {
		return res, fmt.Errorf("expected one rule plan for %s, got %d", id, len(plans))
	}
	pl := plans[0]
	if pl.Status == "unavailable" {
		res.State = "unavailable"
		res.Reason = pl.Reason
		if created {
			removeUnused(dir)
		}
		return res, errors.New(pl.Reason)
	}
	if pl.Status != "ok" {
		res.State = "incomplete"
		res.Reason = pl.Reason
		return res, errors.New(pl.Reason)
	}
	return hooks.result, nil
}
