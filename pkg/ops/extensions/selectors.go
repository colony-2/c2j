package extensions

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/colony-2/c2j/internal/jsonexact"
	"github.com/colony-2/c2j/pkg/execution"
	"github.com/colony-2/c2j/pkg/git/selectorcache"
	"github.com/colony-2/c2j/pkg/objects"
	"github.com/colony-2/c2j/pkg/secrets"
	"github.com/colony-2/c2j/pkg/toolenv"
	invschema "github.com/invopop/jsonschema"
	jsonschemav6 "github.com/santhosh-tekuri/jsonschema/v6"
	yaml "gopkg.in/yaml.v3"
)

type ResolveOptions struct {
	BaseDir          string
	RepositorySource string
	RepositoryRef    string
	ResolvedRefs     map[string]string
}

type ResolvedSelectorPath struct {
	Selector         string
	ResolvedSelector string
	ResolvedCommit   string
	ProjectRoot      string
	Dir              string
}

type ResolvedOp struct {
	Nix              *toolenv.NixPackage `json:",omitempty"`
	NixRoot          string              `json:",omitempty"`
	FixtureManifest  bool                `json:",omitempty"`
	Selector         string
	ResolvedSelector string
	ResolvedCommit   string
	ProjectRoot      string
	OpDir            string
	SpecPath         string
	Spec             ExtensionOpSpec

	inputSchemaDoc  *invschema.Schema
	outputSchemaDoc *invschema.Schema
	compiledInput   *jsonschemav6.Schema
	compiledOutput  *jsonschemav6.Schema
	inputDefaults   *InputDefaults
	artifactFiles   []string
}

// Durable manifests can contain int64 artifact keys in defaults. Preserve their
// JSON integers rather than rounding generic schema values through float64.
func (r *ResolvedOp) UnmarshalJSON(data []byte) error {
	type wire ResolvedOp
	return jsonexact.Unmarshal(data, (*wire)(r))
}

func IsSelector(selector string) bool {
	return IsLocalSelector(selector) || isGitOpSelector(selector) || IsNixSelector(selector)
}

func IsNixSelector(selector string) bool {
	return strings.HasPrefix(strings.TrimSpace(selector), "nix:")
}

func IsLocalSelector(selector string) bool {
	selector = strings.TrimSpace(selector)
	return strings.HasPrefix(selector, "./") || strings.HasPrefix(selector, "../")
}

func Resolve(ctx context.Context, selector string, opts ResolveOptions) (*ResolvedOp, error) {
	if IsNixSelector(selector) {
		return describeNixOp(ctx, strings.TrimSpace(selector), opts)
	}
	resolvedPath, err := ResolvePath(ctx, selector, opts)
	if err != nil {
		return nil, err
	}
	return loadResolvedOpFromPath(resolvedPath)
}

func ResolvePath(ctx context.Context, selector string, opts ResolveOptions) (*ResolvedSelectorPath, error) {
	selector = strings.TrimSpace(selector)
	switch {
	case IsLocalSelector(selector):
		if strings.TrimSpace(opts.RepositorySource) != "" && strings.TrimSpace(opts.RepositoryRef) != "" {
			return resolveSameRepoSelectorPath(ctx, selector, opts)
		}
		return resolveLocalSelectorPath(selector, opts)
	case isGitOpSelector(selector):
		return resolveGitSelectorPath(ctx, selector, opts)
	default:
		return nil, fmt.Errorf("unsupported extension selector %q", selector)
	}
}

func (r *ResolvedOp) ValidateInvocationInputs(raw map[string]interface{}) error {
	if err := secrets.ValidateSchema(r.Spec.InputSchema, raw, false); err != nil {
		return err
	}
	return r.validateInputSchema(raw)
}
func (r *ResolvedOp) ValidateMaterializedInputs(raw map[string]interface{}) error {
	if err := secrets.ValidateSchema(r.Spec.InputSchema, raw, true); err != nil {
		return err
	}
	return r.validateInputSchema(raw)
}
func (r *ResolvedOp) validateInputSchema(raw map[string]interface{}) error {
	if _, err := r.ArtifactFileKeys(raw); err != nil {
		return err
	}
	payload := raw
	if r.compiledInput != nil {
		value, err := objects.JSONValue(payload)
		if err != nil {
			return err
		}
		if _, err := objects.Collect(value); err != nil {
			return err
		}
		if err := r.compiledInput.Validate(value); err != nil {
			return err
		}
		return nil
	}
	if r.inputSchemaDoc != nil {
		for _, req := range r.inputSchemaDoc.Required {
			if _, ok := payload[req]; !ok {
				return fmt.Errorf("missing required field: %s", req)
			}
		}
	}
	return nil
}

func (r *ResolvedOp) ApplyInvocationDefaults(raw map[string]interface{}) (bool, error) {
	if r == nil {
		return false, nil
	}
	payload := make(map[string]interface{}, len(raw))
	for key, value := range raw {
		payload[key] = value
	}
	changed := false
	if r.inputDefaults != nil {
		var err error
		changed, err = r.inputDefaults.Apply(payload)
		if err != nil {
			return false, err
		}
	}
	defaulted, err := secrets.ApplySchemaDefaults(r.Spec.InputSchema, payload)
	if err != nil {
		return false, err
	}
	if !reflect.DeepEqual(payload, defaulted) {
		changed = true
	}
	payload = defaulted.(map[string]any)
	for key, value := range payload {
		raw[key] = value
	}
	return changed, nil
}

func (r *ResolvedOp) WorkingDir() string {
	return r.OpDir
}

func (r *ResolvedOp) ZeroOutput() map[string]interface{} {
	return zeroObjectFromSchema(r.Spec.OutputSchema)
}

func resolveLocalSelectorPath(selector string, opts ResolveOptions) (*ResolvedSelectorPath, error) {
	baseDirs, err := resolveLocalBaseDirs(opts.BaseDir)
	if err != nil {
		return nil, err
	}
	var firstErr error
	for _, baseDir := range baseDirs {
		opDir := filepath.Clean(filepath.Join(baseDir, selector))
		rel, err := filepath.Rel(baseDir, opDir)
		if err != nil {
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			if firstErr == nil {
				firstErr = fmt.Errorf("local selector %q escapes base directory %q", selector, baseDir)
			}
			continue
		}
		if _, statErr := os.Stat(opDir); statErr == nil {
			return &ResolvedSelectorPath{
				Selector:    selector,
				ProjectRoot: baseDir,
				Dir:         opDir,
			}, nil
		} else if firstErr == nil {
			firstErr = statErr
		}
	}
	if firstErr != nil {
		return nil, firstErr
	}
	return nil, fmt.Errorf("failed to determine local selector base directory")
}

func resolveSameRepoSelectorPath(ctx context.Context, selector string, opts ResolveOptions) (*ResolvedSelectorPath, error) {
	repoURL, err := normalizeGitRepositorySource(opts.RepositorySource)
	if err != nil {
		return nil, err
	}
	ref := strings.TrimSpace(opts.RepositoryRef)
	if ref == "" {
		return nil, fmt.Errorf("repository ref is required for same-repo selector %q", selector)
	}
	if strings.HasPrefix(selector, "../") {
		return nil, fmt.Errorf("same-repo selector %q must not escape the recipe source repo", selector)
	}
	opPath := strings.TrimPrefix(selector, "./")
	return resolveGitSelectorPath(ctx, fmt.Sprintf("git+%s//%s@%s", repoURL, path.Clean(opPath), ref), opts)
}

func resolveLocalBaseDirs(baseDir string) ([]string, error) {
	candidates := []string{}
	if strings.TrimSpace(baseDir) != "" {
		candidates = append(candidates, baseDir)
	}
	if found, err := findRepoRoot(""); err == nil && found != "" {
		candidates = append(candidates, found)
	}
	if wd, err := os.Getwd(); err == nil {
		candidates = append(candidates, wd)
	}
	seen := map[string]struct{}{}
	baseDirs := make([]string, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate == "" {
			continue
		}
		abs, err := filepath.Abs(candidate)
		if err != nil {
			continue
		}
		if _, ok := seen[abs]; ok {
			continue
		}
		seen[abs] = struct{}{}
		baseDirs = append(baseDirs, abs)
	}
	if len(baseDirs) == 0 {
		return nil, fmt.Errorf("failed to determine local selector base directory")
	}
	return baseDirs, nil
}

func findRepoRoot(startDir string) (string, error) {
	if startDir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		startDir = wd
	}

	dir, err := filepath.Abs(startDir)
	if err != nil {
		return "", err
	}

	for {
		if _, err := os.Stat(filepath.Join(dir, ".git")); err == nil {
			return dir, nil
		}
		if _, err := os.Stat(filepath.Join(dir, "go.work")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			break
		}
		dir = parent
	}
	return "", nil
}

func resolveGitSelectorPath(ctx context.Context, selector string, opts ResolveOptions) (*ResolvedSelectorPath, error) {
	parsed, err := parseGitOpSelector(selector)
	if err != nil {
		return nil, err
	}

	refKey := selectorcache.RepoRefKey(parsed.RepositoryURL, parsed.Ref)
	resolved, err := selectorcache.Default().Resolve(ctx, selectorcache.ResolveRequest{
		RepositoryURL: parsed.RepositoryURL,
		Ref:           parsed.Ref,
		PinnedCommit:  strings.TrimSpace(opts.ResolvedRefs[refKey]),
	})
	if err != nil {
		return nil, err
	}
	return &ResolvedSelectorPath{
		Selector:         selector,
		ResolvedSelector: parsed.WithRef(resolved.Commit),
		ResolvedCommit:   resolved.Commit,
		ProjectRoot:      resolved.SourceDir,
		Dir:              filepath.Join(resolved.SourceDir, parsed.OpPath),
	}, nil
}

func loadResolvedOpFromPath(path *ResolvedSelectorPath) (*ResolvedOp, error) {
	if path == nil {
		return nil, fmt.Errorf("resolved selector path is required")
	}
	return loadResolvedOp(path.Selector, path.ResolvedSelector, path.ResolvedCommit, path.ProjectRoot, path.Dir)
}

func loadResolvedOp(submittedSelector string, resolvedSelector string, resolvedCommit string, projectRoot string, opDir string) (*ResolvedOp, error) {
	specPath := filepath.Join(opDir, "op.yaml")
	if _, err := os.Stat(specPath); os.IsNotExist(err) {
		alt := filepath.Join(opDir, "op.yml")
		if _, err2 := os.Stat(alt); err2 == nil {
			specPath = alt
		} else {
			return nil, fmt.Errorf("extension selector %q missing op.yaml", submittedSelector)
		}
	}

	specBytes, err := os.ReadFile(specPath)
	if err != nil {
		return nil, fmt.Errorf("reading %s: %w", specPath, err)
	}
	return decodeResolvedOp(submittedSelector, resolvedSelector, resolvedCommit, projectRoot, opDir, specPath, specBytes, false)
}

func decodeResolvedOp(submittedSelector, resolvedSelector, resolvedCommit, projectRoot, opDir, specPath string, specBytes []byte, fixture bool) (*ResolvedOp, error) {
	if err := validateExtensionOpManifest(specBytes); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", specPath, err)
	}

	var spec ExtensionOpSpec
	if err := yaml.Unmarshal(specBytes, &spec); err != nil {
		return nil, fmt.Errorf("parsing %s: %w", specPath, err)
	}
	if spec.InputSchema == nil {
		return nil, fmt.Errorf("extension selector %q missing required input_schema", submittedSelector)
	}
	if spec.OutputSchema == nil {
		return nil, fmt.Errorf("extension selector %q missing required output_schema", submittedSelector)
	}

	resolved := &ResolvedOp{
		FixtureManifest:  fixture,
		Selector:         submittedSelector,
		ResolvedSelector: resolvedSelector,
		ResolvedCommit:   resolvedCommit,
		ProjectRoot:      projectRoot,
		OpDir:            opDir,
		SpecPath:         specPath,
		Spec:             spec,
	}
	if strings.TrimSpace(resolved.Spec.Name) == "" {
		resolved.Spec.Name = filepath.Base(opDir)
		if fixture {
			resolved.Spec.Name = path.Base(path.Dir(specPath))
		}
	}
	return RestoreResolvedOp(resolved)
}

// RestoreResolvedOp reconstructs validators from a durable manifest without source I/O.
func RestoreResolvedOp(resolved *ResolvedOp) (*ResolvedOp, error) {
	if resolved.Nix != nil {
		if err := validateNixManifest(resolved); err != nil {
			return nil, err
		}
	}
	spec := resolved.Spec
	if err := spec.Python.Validate(); err != nil {
		return nil, err
	}
	submittedSelector := resolved.Selector
	names, err := artifactFileProperties(spec.InputSchema, spec.OutputSchema)
	if err != nil {
		return nil, fmt.Errorf("extension selector %q: %w", submittedSelector, err)
	}
	resolved.artifactFiles = names
	if secrets.HasAnnotation(spec.OutputSchema) {
		return nil, fmt.Errorf("extension selector %q: secret output annotations are not supported", submittedSelector)
	}
	for _, ref := range spec.Dependencies {
		if _, _, err := execution.ParsePackage(ref); err != nil {
			return nil, err
		}
	}
	if doc, compiled, err := parseSchema(spec.InputSchema); err == nil {
		resolved.inputSchemaDoc = doc
		resolved.compiledInput = compiled
		defaults, defaultsErr := BuildInputDefaults(spec.InputSchema, compiled)
		if defaultsErr != nil {
			return nil, fmt.Errorf("extension selector %q input defaults are invalid: %w", submittedSelector, defaultsErr)
		}
		resolved.inputDefaults = defaults
	} else {
		return nil, fmt.Errorf("extension selector %q input_schema is invalid: %w", submittedSelector, err)
	}
	if doc, compiled, err := parseSchema(spec.OutputSchema); err == nil {
		resolved.outputSchemaDoc = doc
		resolved.compiledOutput = compiled
	} else {
		return nil, fmt.Errorf("extension selector %q output_schema is invalid: %w", submittedSelector, err)
	}
	return resolved, nil
}

func zeroObjectFromSchema(schema map[string]any) map[string]interface{} {
	return zeroObjectFromSchemaRoot(schema, schema)
}
func zeroObjectFromSchemaRoot(schema, root map[string]any) map[string]interface{} {
	if len(schema) == 0 {
		return map[string]interface{}{}
	}
	propsRaw, ok := schema["properties"].(map[string]any)
	if !ok || len(propsRaw) == 0 {
		return map[string]interface{}{}
	}
	out := make(map[string]interface{}, len(propsRaw))
	for key, raw := range propsRaw {
		fieldSchema, _ := raw.(map[string]any)
		out[key] = zeroValueFromSchemaRoot(fieldSchema, root)
	}
	return out
}

func zeroValueFromSchema(schema map[string]any) interface{} {
	return zeroValueFromSchemaRoot(schema, schema)
}
func zeroValueFromSchemaRoot(schema, root map[string]any) interface{} {
	if typ := validationObjectType(schema, root, map[string]bool{}); typ != "" {
		return objects.ValidationRef(typ)
	}
	if len(schema) == 0 {
		return nil
	}
	switch schemaType := schema["type"].(type) {
	case string:
		switch schemaType {
		case "object":
			return zeroObjectFromSchemaRoot(schema, root)
		case "array":
			return []interface{}{}
		case "string":
			return ""
		case "boolean":
			return false
		case "integer", "number":
			return 0
		default:
			return nil
		}
	case []interface{}:
		for _, item := range schemaType {
			if s, ok := item.(string); ok && s != "null" {
				return zeroValueFromSchemaRoot(map[string]any{"type": s, "properties": schema["properties"]}, root)
			}
		}
	}
	if propsRaw, ok := schema["properties"].(map[string]any); ok && len(propsRaw) > 0 {
		return zeroObjectFromSchemaRoot(schema, root)
	}
	return nil
}

type gitOpSelector struct {
	Raw           string
	RepositoryURL string
	OpPath        string
	Ref           string
}

func (s gitOpSelector) WithRef(ref string) string {
	return fmt.Sprintf("git+%s//%s@%s", s.RepositoryURL, s.OpPath, ref)
}

func isGitOpSelector(selector string) bool {
	return strings.HasPrefix(strings.TrimSpace(selector), "git+")
}

func IsPinnedGitSelector(selector string) bool {
	parsed, err := parseGitOpSelector(selector)
	if err != nil || selector != parsed.WithRef(parsed.Ref) || (len(parsed.Ref) != 40 && len(parsed.Ref) != 64) {
		return false
	}
	for _, char := range parsed.Ref {
		if !(char >= '0' && char <= '9' || char >= 'a' && char <= 'f') {
			return false
		}
	}
	return true
}

func verifiedLabelSelector(ctx context.Context, resolved *ResolvedOp, pinned string) bool {
	if resolved == nil || resolved.Nix != nil || !isGitOpSelector(resolved.Selector) || resolved.ResolvedSelector != pinned || !IsPinnedGitSelector(pinned) {
		return false
	}
	actual, err := resolveGitSelectorPath(ctx, pinned, ResolveOptions{})
	if err != nil || actual.ResolvedCommit != resolved.ResolvedCommit || actual.ProjectRoot != resolved.ProjectRoot || actual.Dir != resolved.OpDir {
		return false
	}
	for _, name := range []string{resolved.OpDir, resolved.SpecPath, resolved.WorkingDir()} {
		real, err := filepath.EvalSymlinks(name)
		rel, relErr := filepath.Rel(actual.ProjectRoot, name)
		if err != nil || relErr != nil || real != filepath.Clean(name) || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
			return false
		}
	}
	head := exec.CommandContext(ctx, "git", "-C", actual.ProjectRoot, "rev-parse", "HEAD")
	commit, err := head.Output()
	if err != nil || strings.TrimSpace(string(commit)) != actual.ResolvedCommit {
		return false
	}
	parsed, err := parseGitOpSelector(pinned)
	if err != nil {
		return false
	}
	origin := exec.CommandContext(ctx, "git", "-C", actual.ProjectRoot, "config", "--local", "--get", "remote.origin.url")
	repository, err := origin.Output()
	if err != nil || strings.TrimSpace(string(repository)) != parsed.RepositoryURL {
		return false
	}
	status := exec.CommandContext(ctx, "git", "--no-optional-locks", "-C", actual.ProjectRoot, "-c", "core.fsmonitor=false", "status", "--porcelain", "-z", "--untracked-files=all", "--ignored")
	dirty, err := status.Output()
	if err != nil || (len(dirty) != 0 && string(dirty) != "?? .c2j-source-cache.json\x00") {
		return false
	}
	manifest, err := loadResolvedOpFromPath(actual)
	return err == nil && manifest.SpecPath == resolved.SpecPath && reflect.DeepEqual(manifest.Spec, resolved.Spec)
}

func GitSelectorRepoRefKey(selector string) (string, bool, error) {
	if !isGitOpSelector(selector) {
		return "", false, nil
	}
	parsed, err := parseGitOpSelector(selector)
	if err != nil {
		return "", true, err
	}
	return selectorcache.RepoRefKey(parsed.RepositoryURL, parsed.Ref), true, nil
}

func NormalizeGitRepositorySourceForSelector(source string) (string, error) {
	return normalizeGitRepositorySource(source)
}

func normalizeGitRepositorySource(source string) (string, error) {
	source = strings.TrimSpace(source)
	if source == "" {
		return "", fmt.Errorf("git repository source is required")
	}

	if isLikelyLocalPath(source) {
		absPath, err := filepath.Abs(source)
		if err != nil {
			return "", fmt.Errorf("resolve local repository path %q: %w", source, err)
		}
		return (&url.URL{Scheme: "file", Path: filepath.ToSlash(absPath)}).String(), nil
	}
	if strings.HasPrefix(source, "git@") {
		return normalizeSCPGitRemote(source)
	}

	parsed, err := url.Parse(source)
	if err == nil && parsed.Scheme != "" {
		switch parsed.Scheme {
		case "file":
			absPath, absErr := filepath.Abs(parsed.Path)
			if absErr != nil {
				return "", fmt.Errorf("resolve file repository source %q: %w", source, absErr)
			}
			return (&url.URL{Scheme: "file", Path: filepath.ToSlash(absPath)}).String(), nil
		case "http", "https", "ssh":
			return source, nil
		default:
			return "", fmt.Errorf("unsupported git repository scheme %q", parsed.Scheme)
		}
	}

	if looksLikeCanonicalRepositoryRef(source) {
		trimmed := strings.TrimSuffix(source, ".git")
		return "https://" + trimmed + ".git", nil
	}
	return "", fmt.Errorf("unsupported git repository source %q", source)
}

func isLikelyLocalPath(source string) bool {
	switch {
	case strings.HasPrefix(source, "/"):
		return true
	case source == "." || source == "..":
		return true
	case strings.HasPrefix(source, "./"), strings.HasPrefix(source, "../"):
		return true
	}
	if _, err := os.Stat(source); err == nil {
		return true
	}
	return false
}

func looksLikeCanonicalRepositoryRef(source string) bool {
	parts := strings.Split(strings.TrimSpace(source), "/")
	if len(parts) < 3 {
		return false
	}
	return strings.Contains(parts[0], ".")
}

func normalizeSCPGitRemote(source string) (string, error) {
	colonIdx := strings.Index(source, ":")
	if colonIdx <= 0 || colonIdx >= len(source)-1 {
		return "", fmt.Errorf("unsupported git repository source %q", source)
	}
	host := source[:colonIdx]
	repoPath := path.Clean(source[colonIdx+1:])
	if repoPath == "." || repoPath == ".." || strings.HasPrefix(repoPath, "../") {
		return "", fmt.Errorf("unsupported git repository source %q", source)
	}
	return "ssh://" + host + "/" + repoPath, nil
}

func parseGitOpSelector(selector string) (gitOpSelector, error) {
	selector = strings.TrimSpace(selector)
	if selector == "" {
		return gitOpSelector{}, fmt.Errorf("git extension selector is required")
	}
	if !isGitOpSelector(selector) {
		return gitOpSelector{}, fmt.Errorf("git extension selector must start with git+")
	}

	atIdx := strings.LastIndex(selector, "@")
	if atIdx <= 0 || atIdx == len(selector)-1 {
		return gitOpSelector{}, fmt.Errorf("git extension selector %q must include a non-empty @<ref> suffix", selector)
	}
	beforeRef := selector[:atIdx]
	ref := strings.TrimSpace(selector[atIdx+1:])
	if ref == "" {
		return gitOpSelector{}, fmt.Errorf("git extension selector %q has an empty ref", selector)
	}

	delimIdx := strings.LastIndex(beforeRef, "//")
	if delimIdx <= 0 || delimIdx >= len(beforeRef)-2 {
		return gitOpSelector{}, fmt.Errorf("git extension selector %q must include //<repo-relative-path>", selector)
	}

	repositoryURL := beforeRef[:delimIdx]
	opPath := beforeRef[delimIdx+2:]
	if strings.TrimSpace(opPath) == "" {
		return gitOpSelector{}, fmt.Errorf("git extension selector %q has an empty op path", selector)
	}
	if strings.Contains(opPath, "\\") {
		return gitOpSelector{}, fmt.Errorf("git extension selector %q must use forward slashes in op paths", selector)
	}

	normalizedPath := path.Clean(opPath)
	if normalizedPath == "." || normalizedPath == ".." || strings.HasPrefix(normalizedPath, "../") || strings.HasPrefix(normalizedPath, "/") {
		return gitOpSelector{}, fmt.Errorf("git extension selector %q has an invalid op path %q", selector, opPath)
	}

	parsedURL, err := url.Parse(strings.TrimPrefix(repositoryURL, "git+"))
	if err != nil {
		return gitOpSelector{}, fmt.Errorf("parse git repository URL %q: %w", repositoryURL, err)
	}
	switch parsedURL.Scheme {
	case "file", "ssh", "http", "https":
	default:
		return gitOpSelector{}, fmt.Errorf("unsupported git extension selector scheme %q", parsedURL.Scheme)
	}

	return gitOpSelector{
		Raw:           selector,
		RepositoryURL: strings.TrimPrefix(repositoryURL, "git+"),
		OpPath:        normalizedPath,
		Ref:           ref,
	}, nil
}

// Resolve object contracts used by dry-run output placeholders, including reusable
// local definitions. A visited set keeps recursive schema references finite.
func validationObjectType(schema, root map[string]any, seen map[string]bool) string {
	if typ, ok := schema["x-c2j-object-type"].(string); ok {
		return typ
	}
	if ref, ok := schema["$ref"].(string); ok && strings.HasPrefix(ref, "#/") && !seen[ref] {
		seen[ref] = true
		pointer, err := url.PathUnescape(strings.TrimPrefix(ref, "#/"))
		if err == nil {
			target := root
			for _, part := range strings.Split(pointer, "/") {
				part = strings.ReplaceAll(strings.ReplaceAll(part, "~1", "/"), "~0", "~")
				target, _ = target[part].(map[string]any)
			}
			if typ := validationObjectType(target, root, seen); typ != "" {
				return typ
			}
		}
	}
	for _, key := range []string{"allOf", "anyOf", "oneOf"} {
		branches, _ := schema[key].([]any)
		for _, branch := range branches {
			sub, _ := branch.(map[string]any)
			if typ := validationObjectType(sub, root, seen); typ != "" {
				return typ
			}
		}
	}
	return ""
}
