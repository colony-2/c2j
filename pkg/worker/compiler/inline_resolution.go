package compiler

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/colony-2/c2j/pkg/configuration"
	"github.com/colony-2/c2j/pkg/git/selectorcache"
	"github.com/colony-2/c2j/pkg/gitprofile"
	"github.com/colony-2/c2j/pkg/hookpolicy"
	extops "github.com/colony-2/c2j/pkg/ops/extensions"
	"github.com/colony-2/c2j/pkg/permissions"
	"github.com/colony-2/c2j/pkg/recipe"
	"github.com/colony-2/c2j/pkg/template/extensionfuncs"
)

const recipeSourceKindLocalFile = "localFile"

type InlineResolutionOptions struct {
	ProjectID  string
	RootFile   string
	WorkingDir string
	Resolver   RecipeSourceResolver
	RootSource *RecipeSourceResolution
	// Runtime late capture carries the original caller's effective include
	// authority and binds each source's CEL imports before merging descendants.
	lateAuthority *permissions.State
}

type InlineResolutionResult struct {
	Recipe recipe.Recipe
}

func ResolveInlineRecipes(ctx context.Context, rec recipe.Recipe, opts InlineResolutionOptions) (InlineResolutionResult, error) {
	resolver := opts.Resolver
	if resolver == nil {
		resolver = NewRecipeSourceResolver(RecipeSourceResolverOptions{})
	}
	r := &inlineRecipeResolver{
		projectID:           strings.TrimSpace(opts.ProjectID),
		resolver:            resolver,
		gitRefs:             make(map[string]string),
		bindFunctionSources: opts.lateAuthority != nil,
	}
	if opts.lateAuthority != nil {
		ctx = context.WithValue(ctx, inlineAuthorityKey{}, *opts.lateAuthority)
	}
	for key, value := range gitRefPinsFromRecipeSourceValue(opts.RootSource) {
		r.gitRefs[key] = value
	}
	rootSource, err := r.rootSourceContext(opts)
	if err != nil {
		return InlineResolutionResult{}, err
	}
	r.rootRepository = sourceRepositoryIdentity(rootSource)
	if m := rec.GetMetadata().Internal; m != nil && m.RootRepository != nil {
		r.rootRepository = *m.RootRepository
	}
	expanded, err := r.expandRecipe(ctx, rec, rootSource)
	if err != nil {
		return InlineResolutionResult{}, err
	}
	if err := validateIncludePermissionBoundaries(expanded); err != nil {
		return InlineResolutionResult{}, err
	}
	setRoot := func(meta *recipe.NodeMetadata) {
		if meta.Internal == nil {
			meta.Internal = &recipe.NodeInternalMetadata{}
		}
		root := r.rootRepository
		meta.Internal.RootRepository = &root
		if r.bindFunctionSources {
			meta.Internal.FunctionPackages = r.capturedFunctions
		}
	}
	switch v := expanded.RecipeImpl.(type) {
	case *recipe.RecipeParallel:
		setRoot(&v.NodeMetadata)
	case *recipe.RecipeSequence:
		setRoot(&v.NodeMetadata)
	case *recipe.RecipeState:
		setRoot(&v.NodeMetadata)
	case *recipe.RecipeOp:
		setRoot(&v.NodeMetadata)
	case *recipe.RecipeChildGroup:
		setRoot(&v.NodeMetadata)
	}
	return InlineResolutionResult{Recipe: expanded}, nil
}

type inlineRecipeResolver struct {
	rootRepository      string
	projectID           string
	resolver            RecipeSourceResolver
	gitRefs             map[string]string
	extensions          recipe.ExtensionImports
	depth               int
	bindFunctionSources bool
	capturedFunctions   []recipe.FunctionPackageSnapshot
}

type inlineRecipeSourceContext struct {
	LocalFile string
	LocalDir  string

	GitRepositoryURL string
	GitRef           string
	GitRecipePath    string
	GitRecipeDir     string
}

type loadedInlineRecipe struct {
	TrustedSource      bool
	PermissionBoundary bool
	Recipe             recipe.Recipe
	Raw                []byte
	Snapshot           recipe.RecipeSourceSnapshot
	SourceContext      inlineRecipeSourceContext
}

func (r *inlineRecipeResolver) rootSourceContext(opts InlineResolutionOptions) (inlineRecipeSourceContext, error) {
	if opts.RootSource != nil && opts.RootSource.SourceKind == RecipeSourceKindGit {
		parsed, err := parseGitRecipeSelector(opts.RootSource.EffectiveSelector())
		if err != nil {
			return inlineRecipeSourceContext{}, err
		}
		ref := strings.TrimSpace(opts.RootSource.ResolvedCommit)
		if ref == "" {
			ref = parsed.Ref
		}
		return inlineRecipeSourceContext{
			GitRepositoryURL: parsed.RepositoryURL,
			GitRef:           ref,
			GitRecipePath:    parsed.RecipePath,
			GitRecipeDir:     path.Dir(parsed.RecipePath),
		}, nil
	}

	rootFile := strings.TrimSpace(opts.RootFile)
	if rootFile == "" {
		return inlineRecipeSourceContext{}, nil
	}
	if !filepath.IsAbs(rootFile) {
		base := strings.TrimSpace(opts.WorkingDir)
		if base == "" {
			base = "."
		}
		abs, err := filepath.Abs(filepath.Join(base, rootFile))
		if err != nil {
			return inlineRecipeSourceContext{}, fmt.Errorf("resolve root recipe file %q: %w", rootFile, err)
		}
		rootFile = abs
	}
	return inlineRecipeSourceContext{
		LocalFile: rootFile,
		LocalDir:  filepath.Dir(rootFile),
	}, nil
}

func (r *inlineRecipeResolver) expandRecipe(ctx context.Context, rec recipe.Recipe, source inlineRecipeSourceContext) (recipe.Recipe, error) {
	if r.bindFunctionSources {
		var err error
		ctx, err = lateInlinePermissionContext(ctx, rec.GetMetadata().NodeMetadata)
		if err != nil {
			return recipe.Recipe{}, err
		}
		meta := recipeMetadataPtr(&rec)
		imports := append([]recipe.ExtensionFunctionImport(nil), meta.Extensions.Functions...)
		for i := range imports {
			if extops.IsLocalSelector(imports[i].Selector) && source.GitRepositoryURL != "" {
				imports[i].Selector = fmt.Sprintf("git+%s//%s@%s", source.GitRepositoryURL, path.Clean(imports[i].Selector), source.GitRef)
			}
		}
		meta.Extensions.Functions = imports
	}
	ctx = inlinePermissionContext(ctx, rec.GetMetadata().NodeMetadata)
	if spec := rec.GetMetadata().GitProfile; spec != nil {
		ctx = context.WithValue(ctx, inlineGitProfileKey{}, spec)
	}

	if r.bindFunctionSources && len(rec.GetMetadata().Extensions.Functions) > 0 {
		functionCtx, closeScope, err := inlineSourceGitProfile(ctx)
		if err != nil {
			return recipe.Recipe{}, err
		}
		defer closeScope()
		imports := rec.GetMetadata().Extensions.Functions
		var selectors []string
		for _, imp := range imports {
			selectors = append(selectors, imp.Selector)
		}
		pins, err := resolveSelectors(functionCtx, selectors, extops.ResolveOptions{RepositorySource: source.GitRepositoryURL, RepositoryRef: source.GitRef})
		if err != nil {
			return recipe.Recipe{}, err
		}
		imports = resolvedFunctionImports(imports, pins.ResolvedSelectors)
		packages, err := extensionfuncs.CapturePackages(functionCtx, imports, extensionfuncs.BuildOptions{RepositorySource: source.GitRepositoryURL, RepositoryRef: source.GitRef, ResolvedRefs: pins.ResolvedGitRefs})
		if err != nil {
			return recipe.Recipe{}, err
		}
		for _, pkg := range packages {
			exists := false
			for _, old := range r.capturedFunctions {
				if old.Selector == pkg.Selector {
					exists = true
					break
				}
			}
			if !exists {
				r.capturedFunctions = append(r.capturedFunctions, pkg)
			}
		}
		recipeMetadataPtr(&rec).Extensions.Functions = imports
	}
	switch node := rec.RecipeImpl.(type) {
	case *recipe.RecipeParallel:
		expanded, err := r.expandNodeList(ctx, node.Parallel.Branches, source, []string{"root", "parallel"})
		if err != nil {
			return recipe.Recipe{}, err
		}
		out := *node
		out.Parallel.Branches = expanded
		mergeRecipeExtensions(&out.RecipeMetadata, r.extensions)
		return rec.WithImplementation(&out), nil
	case *recipe.RecipeSequence:
		expanded, err := r.expandNodeList(ctx, node.Sequence, source, []string{"root"})
		if err != nil {
			return recipe.Recipe{}, err
		}
		out := *node
		out.Sequence = expanded
		mergeRecipeExtensions(&out.RecipeMetadata, r.extensions)
		return rec.WithImplementation(&out), nil
	case *recipe.RecipeState:
		expanded, err := r.expandStateMap(ctx, node.States, source, []string{"root"})
		if err != nil {
			return recipe.Recipe{}, err
		}
		out := *node
		out.States = expanded
		mergeRecipeExtensions(&out.RecipeMetadata, r.extensions)
		return rec.WithImplementation(&out), nil
	case *recipe.RecipeOp:
		return rec, nil
	case *recipe.RecipeChildGroup:
		return rec, nil
	default:
		return recipe.Recipe{}, fmt.Errorf("unsupported recipe type %T", rec.RecipeImpl)
	}
}

func (r *inlineRecipeResolver) expandNodeList(ctx context.Context, nodes []recipe.Node, source inlineRecipeSourceContext, pathParts []string) ([]recipe.Node, error) {
	out := make([]recipe.Node, 0, len(nodes))
	for i, node := range nodes {
		expanded, err := r.expandNode(ctx, node, source, append(pathParts, fmt.Sprintf("[%d]", i)), "")
		if err != nil {
			return nil, err
		}
		out = append(out, expanded)
	}
	return out, nil
}

func (r *inlineRecipeResolver) expandStateMap(ctx context.Context, states *recipe.StateMap, source inlineRecipeSourceContext, pathParts []string) (*recipe.StateMap, error) {
	if states == nil {
		return nil, nil
	}
	out := &recipe.StateMap{
		Initial: states.Initial,
		States:  make(map[string]recipe.State, len(states.States)),
	}
	names := make([]string, 0, len(states.States))
	for name := range states.States {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		state := states.States[name]
		expanded, err := r.expandNode(ctx, state.Node, source, append(pathParts, name), name)
		if err != nil {
			return nil, err
		}
		out.States[name] = recipe.State{
			Node:                expanded,
			SingleStateMetadata: state.SingleStateMetadata,
		}
	}
	return out, nil
}

func (r *inlineRecipeResolver) expandNode(ctx context.Context, node recipe.Node, source inlineRecipeSourceContext, pathParts []string, stateKey string) (recipe.Node, error) {
	if _, shared := node.NodeImpl.(*recipe.NodeShared); !shared {
		// The caller fetches the include itself; its new ceiling governs the
		// loaded child's preparation and nested includes, not this bootstrap read.
		if _, include := node.NodeImpl.(*recipe.NodeInclude); !include {
			ctx = inlinePermissionContext(ctx, node.GetMetadata())
			if r.bindFunctionSources {
				var err error
				ctx, err = lateInlinePermissionContext(ctx, node.GetMetadata())
				if err != nil {
					return recipe.Node{}, err
				}
			}
		}
		if spec := node.GetMetadata().GitProfile; spec != nil {
			ctx = context.WithValue(ctx, inlineGitProfileKey{}, spec)
		}
	}
	switch n := node.NodeImpl.(type) {
	case *recipe.NodeInclude:
		return r.expandInclude(ctx, n, source, pathParts, stateKey)
	case *recipe.NodeParallel:
		expanded, err := r.expandNodeList(ctx, n.Parallel.Branches, source, pathParts)
		if err != nil {
			return recipe.Node{}, err
		}
		out := *n
		out.Parallel.Branches = expanded
		return recipe.Node{NodeImpl: &out}, nil
	case *recipe.NodeSequence:
		expanded, err := r.expandNodeList(ctx, n.Sequence, source, pathParts)
		if err != nil {
			return recipe.Node{}, err
		}
		out := *n
		out.Sequence = expanded
		return recipe.Node{NodeImpl: &out}, nil
	case *recipe.NodeState:
		expanded, err := r.expandStateMap(ctx, n.States, source, pathParts)
		if err != nil {
			return recipe.Node{}, err
		}
		out := *n
		out.States = expanded
		return recipe.Node{NodeImpl: &out}, nil
	default:
		return node, nil
	}
}

func (r *inlineRecipeResolver) expandInclude(ctx context.Context, include *recipe.NodeInclude, parentSource inlineRecipeSourceContext, pathParts []string, stateKey string) (recipe.Node, error) {
	if r.depth >= 64 {
		return recipe.Node{}, fmt.Errorf("include nesting exceeds 64; check for an include cycle")
	}
	r.depth++
	defer func() { r.depth-- }()
	if include.Include.Bind != "" {
		if err := validateLateInclude(include, stateKey); err != nil {
			return recipe.Node{}, err
		}
		out := *include
		if stateKey != "" {
			out.ID = stateKey
		}
		if out.Internal == nil || out.Internal.Late == nil {
			out.Internal = &recipe.NodeInternalMetadata{Late: &recipe.LateIncludeMetadata{
				DeclaringSource:     sourceContextSnapshot(parentSource),
				DeclaringRepository: sourceRepositoryIdentity(parentSource),
				RootRepository:      r.rootRepository,
				CallsitePath:        strings.Join(pathParts, "/"),
			}}
		}
		return recipe.Node{NodeImpl: &out}, nil
	}

	if strings.HasPrefix(include.Include.Recipe, "cell://") {
		if _, err := hookpolicy.Reference(include.Include.Recipe); err != nil {
			return recipe.Node{}, err
		}
		out := *include
		if stateKey != "" {
			out.ID = stateKey
		} else if out.ID == "" {
			out.ID = generatedIncludeID("", include.Include.Recipe)
		}
		return recipe.Node{NodeImpl: &out}, nil
	}
	if include.Include.IfMissing != nil {
		return recipe.Node{}, fmt.Errorf("include.if_missing is only supported for cell:// hooks")
	}
	var closeScope func()
	var err error
	ctx, closeScope, err = inlineSourceGitProfile(ctx)
	if err != nil {
		return recipe.Node{}, err
	}
	defer closeScope()

	target := strings.TrimSpace(include.Include.Recipe)
	if target == "" {
		return recipe.Node{}, fmt.Errorf("include at %s must specify a recipe reference", strings.Join(pathParts, "/"))
	}
	var effective *permissions.State
	if authority, ok := ctx.Value(inlineAuthorityKey{}).(permissions.State); ok {
		declared := parentSource
		if isGitRecipeSelector(target) {
			parsed, err := parseGitRecipeSelector(target)
			if err != nil {
				return recipe.Node{}, err
			}
			declared = inlineRecipeSourceContext{GitRepositoryURL: parsed.RepositoryURL}
		} else if !IsLocalRecipeFileReference(target) {
			declared = inlineRecipeSourceContext{}
		}
		boundary := !sameRecipeRepository(parentSource, declared)
		trusted := r.rootRepository != "" && r.rootRepository == sourceRepositoryIdentity(declared)
		child, err := authority.EnterInclude(include.Perms, boundary, trusted)
		if err != nil {
			return recipe.Node{}, fmt.Errorf("include %q: %w", target, err)
		}
		effective = &child
	}

	loaded, err := r.loadIncludedRecipe(ctx, target, parentSource)
	if err != nil {
		return recipe.Node{}, fmt.Errorf("resolve include %q at %s: %w", target, strings.Join(pathParts, "/"), err)
	}
	loaded.PermissionBoundary = !sameRecipeRepository(parentSource, loaded.SourceContext)
	loaded.TrustedSource = r.rootRepository != "" && r.rootRepository == sourceRepositoryIdentity(loaded.SourceContext)
	if err := permissions.ValidateInclude(include.Perms, loaded.PermissionBoundary); err != nil {
		return recipe.Node{}, fmt.Errorf("include %q at %s: %w", target, strings.Join(pathParts, "/"), err)
	}
	if effective != nil {
		ctx = context.WithValue(ctx, inlineAuthorityKey{}, *effective)
		if effective.Limit != nil {
			ctx = gitprofile.WithSecretLimit(ctx, effective.Limit.Secrets.Resolve)
		}
	}
	if include.Perms != nil && include.Perms.JobDB != nil {
		ctx = gitprofile.WithSecretLimit(ctx, include.Perms.JobDB.Secrets.Resolve)
	}
	if include.Perms != nil && include.Perms.Limit != nil && include.Perms.Limit.JobDB != nil {
		ctx = gitprofile.WithSecretLimit(ctx, include.Perms.Limit.JobDB.Secrets.Resolve)
	}
	expandedRecipe, err := r.expandRecipe(ctx, loaded.Recipe, loaded.SourceContext)
	if err != nil {
		return recipe.Node{}, fmt.Errorf("expand include %q at %s: %w", target, strings.Join(pathParts, "/"), err)
	}
	r.extensions.Functions = append(r.extensions.Functions, expandedRecipe.GetMetdata().Extensions.Functions...)

	wrapper, err := inlineWrapperNode(include, expandedRecipe, loaded, strings.Join(pathParts, "/"), stateKey)
	if err != nil {
		return recipe.Node{}, err
	}
	return wrapper, nil
}

type inlineGitProfileKey struct{}

type inlineAuthorityKey struct{}

func lateInlinePermissionContext(ctx context.Context, meta recipe.NodeMetadata) (context.Context, error) {
	if authority, ok := ctx.Value(inlineAuthorityKey{}).(permissions.State); ok {
		child, err := authority.Enter(meta.Perms, false)
		if err != nil {
			return nil, err
		}
		ctx = context.WithValue(ctx, inlineAuthorityKey{}, child)
		if child.Limit != nil {
			ctx = gitprofile.WithSecretLimit(ctx, child.Limit.Secrets.Resolve)
		}
	}
	return ctx, nil
}

func (r *inlineRecipeResolver) loadIncludedRecipe(ctx context.Context, target string, parentSource inlineRecipeSourceContext) (loadedInlineRecipe, error) {
	switch {
	case isGitRecipeSelector(target):
		return r.loadGitRecipe(ctx, target)
	case IsLocalRecipeFileReference(target):
		if parentSource.GitRepositoryURL != "" {
			gitPath := path.Clean(path.Join(parentSource.GitRecipeDir, filepath.ToSlash(target)))
			if gitPath == "." || strings.HasPrefix(gitPath, "../") || strings.HasPrefix(gitPath, "/") {
				return loadedInlineRecipe{}, fmt.Errorf("relative include %q escapes git recipe directory", target)
			}
			ref := strings.TrimSpace(parentSource.GitRef)
			if ref == "" {
				return loadedInlineRecipe{}, fmt.Errorf("relative git include %q has no resolved parent ref", target)
			}
			loaded, err := r.loadGitRecipe(ctx, fmt.Sprintf("git+%s//%s@%s", parentSource.GitRepositoryURL, gitPath, ref))
			if err != nil {
				return loadedInlineRecipe{}, err
			}
			loaded.Snapshot.SubmittedSelector = target
			return loaded, nil
		}
		if parentSource.LocalDir == "" {
			return loadedInlineRecipe{}, fmt.Errorf("relative include %q has no local recipe directory", target)
		}
		localPath := target
		if !filepath.IsAbs(localPath) {
			localPath = filepath.Join(parentSource.LocalDir, target)
		}
		return loadLocalInlineRecipe(localPath, target)
	default:
		return r.loadResolvedRecipe(ctx, target)
	}
}

func loadLocalInlineRecipe(filename string, submitted string) (loadedInlineRecipe, error) {
	abs, err := filepath.Abs(filename)
	if err != nil {
		return loadedInlineRecipe{}, fmt.Errorf("resolve local recipe path %q: %w", filename, err)
	}
	raw, err := os.ReadFile(abs)
	if err != nil {
		return loadedInlineRecipe{}, fmt.Errorf("read local recipe %q: %w", abs, err)
	}
	rec, err := recipe.LoadRecipeFromString(raw)
	if err != nil {
		return loadedInlineRecipe{}, fmt.Errorf("parse local recipe %q: %w", abs, err)
	}
	return loadedInlineRecipe{
		Recipe: recValue(rec),
		Raw:    raw,
		Snapshot: recipe.RecipeSourceSnapshot{
			SourceKind:        recipeSourceKindLocalFile,
			SubmittedSelector: submitted,
			ResolvedSelector:  abs,
		},
		SourceContext: inlineRecipeSourceContext{
			LocalFile: abs,
			LocalDir:  filepath.Dir(abs),
		},
	}, nil
}

func (r *inlineRecipeResolver) loadGitRecipe(ctx context.Context, selector string) (loadedInlineRecipe, error) {
	resolution, err := r.resolveGitRecipe(ctx, selector)
	if err != nil {
		return loadedInlineRecipe{}, err
	}
	loaded, err := r.loadRecipeFromResolution(ctx, resolution)
	if err != nil {
		return loadedInlineRecipe{}, err
	}
	parsed, err := parseGitRecipeSelector(resolution.EffectiveSelector())
	if err != nil {
		return loadedInlineRecipe{}, err
	}
	ref := strings.TrimSpace(resolution.ResolvedCommit)
	if ref == "" {
		ref = parsed.Ref
	}
	loaded.SourceContext = inlineRecipeSourceContext{
		GitRepositoryURL: parsed.RepositoryURL,
		GitRef:           ref,
		GitRecipePath:    parsed.RecipePath,
		GitRecipeDir:     path.Dir(parsed.RecipePath),
	}
	return loaded, nil
}

func (r *inlineRecipeResolver) loadResolvedRecipe(ctx context.Context, selector string) (loadedInlineRecipe, error) {
	resolution, err := r.resolver.Resolve(ctx, r.projectID, selector)
	if err != nil {
		return loadedInlineRecipe{}, err
	}
	return r.loadRecipeFromResolution(ctx, resolution)
}

func (r *inlineRecipeResolver) resolveGitRecipe(ctx context.Context, selector string) (RecipeSourceResolution, error) {
	parsed, err := parseGitRecipeSelector(selector)
	if err != nil {
		return RecipeSourceResolution{}, err
	}
	cacheKey := selectorcache.RepoRefKey(parsed.RepositoryURL, parsed.Ref)
	if commit := r.gitRefs[cacheKey]; strings.TrimSpace(commit) != "" {
		return RecipeSourceResolution{
			SourceKind:        RecipeSourceKindGit,
			SubmittedSelector: selector,
			ResolvedSelector:  parsed.WithRef(commit),
			ResolvedCommit:    commit,
			WasAlreadyPinned:  isFullGitHash(parsed.Ref),
		}, nil
	}
	resolution, err := r.resolver.Resolve(ctx, r.projectID, selector)
	if err != nil {
		return RecipeSourceResolution{}, err
	}
	commit := strings.TrimSpace(resolution.ResolvedCommit)
	if commit == "" {
		resolved, parseErr := parseGitRecipeSelector(resolution.EffectiveSelector())
		if parseErr == nil && isFullGitHash(resolved.Ref) {
			commit = resolved.Ref
		}
	}
	if commit != "" {
		r.gitRefs[cacheKey] = commit
	}
	return resolution, nil
}

func gitRefPinsFromRecipeSourceValue(resolution *RecipeSourceResolution) map[string]string {
	if resolution == nil {
		return nil
	}
	return gitRefPinsFromRecipeSource(*resolution)
}

func (r *inlineRecipeResolver) loadRecipeFromResolution(ctx context.Context, resolution RecipeSourceResolution) (loadedInlineRecipe, error) {
	var raw []byte
	var rec recipe.Recipe
	if loader, ok := r.resolver.(RecipeSourceYAMLLoader); ok {
		yamlBytes, err := loader.LoadYAML(ctx, r.projectID, resolution)
		if err != nil {
			return loadedInlineRecipe{}, err
		}
		parsed, err := recipe.LoadRecipeFromString(yamlBytes)
		if err != nil {
			return loadedInlineRecipe{}, err
		}
		raw = yamlBytes
		rec = recValue(parsed)
	} else {
		loaded, err := r.resolver.Load(ctx, r.projectID, resolution)
		if err != nil {
			return loadedInlineRecipe{}, err
		}
		yamlBytes, err := marshalRecipeYAML(loaded)
		if err != nil {
			return loadedInlineRecipe{}, err
		}
		raw = yamlBytes
		rec = loaded
	}
	return loadedInlineRecipe{
		Recipe:   rec,
		Raw:      raw,
		Snapshot: recipeSourceSnapshot(resolution),
	}, nil
}

func inlineWrapperNode(include *recipe.NodeInclude, rec recipe.Recipe, loaded loadedInlineRecipe, callsitePath string, stateKey string) (recipe.Node, error) {
	inner, innerOutputs, meta, err := includedRecipeRootNode(rec)
	if err != nil {
		return recipe.Node{}, fmt.Errorf("include %q: %w", include.Include.Recipe, err)
	}

	wrapperID := strings.TrimSpace(include.ID)
	if strings.TrimSpace(stateKey) != "" {
		wrapperID = strings.TrimSpace(stateKey)
	}
	if wrapperID == "" {
		wrapperID = generatedIncludeID(meta.ID, include.Include.Recipe)
	}
	innerID := strings.TrimSpace(inner.GetMetadata().ID)
	if innerID == "" || innerID == wrapperID {
		innerID = "root"
		inner = withNodeID(inner, innerID)
	}

	wrapperMeta := include.NodeMetadata
	wrapperMeta.ID = wrapperID
	wrapperMeta.Internal = &recipe.NodeInternalMetadata{
		Inline: &recipe.InlineInclusionMetadata{
			TrustedSource:      loaded.TrustedSource,
			PermissionBoundary: loaded.PermissionBoundary,
			Execution:          meta.Execution,
			LiteralPackages:    rec.LiteralPackages(),
			CallsitePath:       callsitePath,
			RecipeID:           meta.ID,
			RecipeVersion:      meta.Version,
			Source:             loaded.Snapshot,
			ContentSHA256:      sha256Hex(loaded.Raw),
			ResolvedSelectors:  nil,
		},
		CompositeInputSchema:   cloneInputSchema(meta.InputSchema),
		CompositeSchemaVersion: meta.SchemaVersion,
	}

	return recipe.Node{NodeImpl: &recipe.NodeSequence{
		NodeMetadata: wrapperMeta,
		SequenceData: recipe.SequenceData{
			Sequence: []recipe.Node{inner},
			Outputs:  passThroughOutputs(innerID, innerOutputs),
		},
	}}, nil
}

// Compare source repositories, never workspace labels or recipe IDs. Local paths
// must resolve inside the same actual checkout; symlinks cannot launder origin.
func sameRecipeRepository(a, b inlineRecipeSourceContext) bool {
	left := sourceRepositoryIdentity(a)
	return left != "" && left == sourceRepositoryIdentity(b)
}

func sourceRepositoryIdentity(source inlineRecipeSourceContext) string {
	if source.GitRepositoryURL != "" {
		return permissions.RepositoryIdentity(source.GitRepositoryURL)
	}
	return permissions.RepositoryIdentity(source.LocalFile)
}

func includedRecipeRootNode(rec recipe.Recipe) (recipe.Node, map[string]interface{}, recipe.RecipeMetadata, error) {
	switch root := rec.RecipeImpl.(type) {
	case *recipe.RecipeParallel:
		node := &recipe.NodeParallel{NodeMetadata: root.NodeMetadata, ParallelData: root.ParallelData}
		return recipe.Node{NodeImpl: node}, root.Outputs, root.RecipeMetadata, nil
	case *recipe.RecipeSequence:
		meta := root.RecipeMetadata
		node := &recipe.NodeSequence{
			NodeMetadata: meta.NodeMetadata,
			SequenceData: root.SequenceData,
		}
		return recipe.Node{NodeImpl: node}, root.Outputs, meta, nil
	case *recipe.RecipeState:
		meta := root.RecipeMetadata
		node := &recipe.NodeState{
			NodeMetadata:     meta.NodeMetadata,
			StateMachineData: root.StateMachineData,
		}
		return recipe.Node{NodeImpl: node}, root.Outputs, meta, nil
	case *recipe.RecipeOp:
		return recipe.Node{}, nil, recipe.RecipeMetadata{}, fmt.Errorf("root op recipes cannot be included without an explicit output contract; wrap the op in a sequence recipe with outputs")
	case *recipe.RecipeChildGroup:
		return recipe.Node{}, nil, recipe.RecipeMetadata{}, fmt.Errorf("root child_group recipes cannot be included without an explicit output contract; wrap the child_group in a sequence recipe with outputs")
	default:
		return recipe.Node{}, nil, recipe.RecipeMetadata{}, fmt.Errorf("unsupported included recipe type %T", rec.RecipeImpl)
	}
}

func withNodeID(node recipe.Node, id string) recipe.Node {
	switch n := node.NodeImpl.(type) {
	case *recipe.NodeParallel:
		out := *n
		out.ID = id
		return recipe.Node{NodeImpl: &out}
	case *recipe.NodeOp:
		out := *n
		out.ID = id
		return recipe.Node{NodeImpl: &out}
	case *recipe.NodeChildGroup:
		out := *n
		out.ID = id
		return recipe.Node{NodeImpl: &out}
	case *recipe.NodeSequence:
		out := *n
		out.ID = id
		return recipe.Node{NodeImpl: &out}
	case *recipe.NodeState:
		out := *n
		out.ID = id
		return recipe.Node{NodeImpl: &out}
	default:
		return node
	}
}

func passThroughOutputs(innerID string, outputs map[string]interface{}) map[string]interface{} {
	if len(outputs) == 0 {
		return nil
	}
	out := make(map[string]interface{}, len(outputs))
	for key := range outputs {
		out[key] = fmt.Sprintf("${{ sequence[%s].outputs[%s] }}", quoteCELString(innerID), quoteCELString(key))
	}
	return out
}

func quoteCELString(value string) string {
	raw, err := json.Marshal(value)
	if err != nil {
		return `""`
	}
	return string(raw)
}

func generatedIncludeID(recipeID string, ref string) string {
	source := strings.TrimSpace(recipeID)
	if source == "" {
		source = strings.TrimSpace(path.Base(filepath.ToSlash(ref)))
	}
	source = strings.TrimSuffix(source, filepath.Ext(source))
	if source == "" || source == "." || source == "/" {
		source = "recipe"
	}
	var b strings.Builder
	b.WriteString("include_")
	for _, ch := range source {
		switch {
		case ch >= 'a' && ch <= 'z':
			b.WriteRune(ch)
		case ch >= 'A' && ch <= 'Z':
			b.WriteRune(ch)
		case ch >= '0' && ch <= '9':
			b.WriteRune(ch)
		default:
			b.WriteRune('_')
		}
	}
	return strings.TrimRight(b.String(), "_")
}

func recValue(rec *recipe.Recipe) recipe.Recipe {
	if rec == nil {
		return recipe.Recipe{}
	}
	return *rec
}

func recipeSourceSnapshot(resolution RecipeSourceResolution) recipe.RecipeSourceSnapshot {
	return recipe.RecipeSourceSnapshot{
		SourceKind:        string(resolution.SourceKind),
		SubmittedSelector: resolution.SubmittedSelector,
		ResolvedSelector:  resolution.ResolvedSelector,
		ResolvedCommit:    resolution.ResolvedCommit,
		ArtifactName:      resolution.ArtifactName,
		WasAlreadyPinned:  resolution.WasAlreadyPinned,
	}
}

func sha256Hex(raw []byte) string {
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func cloneInputSchema(in map[string]recipe.InputSchema) map[string]recipe.InputSchema {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]recipe.InputSchema, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}

func mergeRecipeExtensions(meta *recipe.RecipeMetadata, additions recipe.ExtensionImports) {
	if meta == nil || len(additions.Functions) == 0 {
		return
	}
	seen := make(map[string]struct{}, len(meta.Extensions.Functions)+len(additions.Functions))
	for _, fn := range meta.Extensions.Functions {
		seen[extensionImportKey(fn)] = struct{}{}
	}
	for _, fn := range additions.Functions {
		key := extensionImportKey(fn)
		if _, ok := seen[key]; ok {
			continue
		}
		meta.Extensions.Functions = append(meta.Extensions.Functions, fn)
		seen[key] = struct{}{}
	}
}

func extensionImportKey(fn recipe.ExtensionFunctionImport) string {
	raw, err := json.Marshal(fn)
	if err != nil {
		return fn.Selector
	}
	return string(raw)
}

func inlinePermissionContext(ctx context.Context, meta recipe.NodeMetadata) context.Context {
	if p := meta.Perms; p != nil && p.Limit != nil && p.Limit.JobDB != nil {
		return gitprofile.WithSecretLimit(ctx, p.Limit.JobDB.Secrets.Resolve)
	}
	return ctx
}

type permissionBoundaryVisitor struct{ recipe.BaseVisitor }

func (v *permissionBoundaryVisitor) VisitNodeSequence(node *recipe.NodeSequence, path []string) (recipe.Node, error) {
	if m := node.Internal; m != nil && m.Inline != nil && m.Inline.PermissionBoundary {
		if err := permissions.ValidateInclude(node.Perms, true); err != nil {
			return recipe.Node{}, fmt.Errorf("include at %s (%s): %w", strings.Join(path, "/"), m.Inline.Source.ResolvedSelector, err)
		}
	}
	return v.BaseVisitor.VisitNodeSequence(node, path)
}

func validateIncludePermissionBoundaries(rec recipe.Recipe) error {
	_, err := recipe.NewNodeWalker(&permissionBoundaryVisitor{}).Walk(rec)
	return err
}

// Apply the declaring source's Git profile and intersected secret ceiling to
// source preparation, including imported CEL packages.
func inlineSourceGitProfile(ctx context.Context) (context.Context, func(), error) {
	closeScope := func() {}
	if parent := gitprofile.FromContext(ctx); parent != nil {
		selection := gitprofile.InheritedSelection(ctx)
		if spec, ok := ctx.Value(inlineGitProfileKey{}).(*recipe.GitProfileSpec); ok {
			value := spec.Value
			if text, ok := value.(string); ok {
				if ref, yes := configuration.Template(text); yes {
					value = ref
				} else if strings.Contains(text, "{{") {
					return nil, nil, fmt.Errorf("Git profile for include loading must be a literal or configuration reference; runtime expressions are unavailable during source expansion")
				}
			}
			selection = gitprofile.Selection{Explicit: true, Value: value}
		}
		// Always fork so inherited include ceilings also apply when the child
		// never selects an explicit Git profile.
		scope, err := parent.Fork(ctx, selection)
		if err != nil {
			return nil, nil, err
		}
		closeScope = scope.Close
		ctx = gitprofile.WithScope(ctx, scope)
	}
	return ctx, closeScope, nil
}
