package compiler

import (
	"maps"
	"reflect"
	"slices"
	"strings"

	packages "github.com/colony-2/c2j-packages"
	"github.com/colony-2/c2j/pkg/execution"
	"github.com/colony-2/c2j/pkg/recipe"
	"github.com/colony-2/c2j/pkg/workflow"
)

type packagePlacement struct {
	selector          string
	unresolvedBase    bool
	inlineBase        *string
	uncertainOverride bool
	scopes            []*packages.Declaration
	unproven          bool
	active            bool
}

func hasLegacyPackage(declaration *packages.Declaration) bool {
	if declaration != nil {
		for _, ref := range declaration.Packages {
			if manager, _, err := packages.ParsePackage(ref); err == nil && manager == "pnpm" {
				return true
			}
		}
	}
	return false
}

func packageSelector(base *string) string {
	if base == nil || *base == "*" {
		return ""
	}
	return *base
}

func (s *executionSession) selectPackageAdvice(base *string, live *packages.Declaration, path []workflow.PackageAdviceStep) *packages.Declaration {
	if !s.planComputed || !slices.Equal(s.plannedPath, path) {
		s.plannedPlacements, s.planOpaque = s.packagePlacements(path)
		s.plannedPath = slices.Clone(path)
		s.planComputed = true
	}
	placements, opaque := s.plannedPlacements, s.planOpaque
	selector := packageSelector(base)
	exact := selector != "" && !strings.Contains(selector, "*")
	if exact && !opaque {
		for index, placement := range placements {
			if !placement.active || !placement.unresolvedBase || placement.unproven {
				continue
			}
			if declaration, ok := joinPackagePlacements([]packagePlacement{placement}); ok && reflect.DeepEqual(declaration, live) {
				placements = slices.Clone(placements)
				placements[index].selector = selector
				placements[index].unresolvedBase = false
			}
			break
		}
	}
	unresolved := slices.ContainsFunc(placements, func(placement packagePlacement) bool {
		return placement.unresolvedBase
	})
	if (opaque || unresolved) && selector != "" {
		if legacy := knownLegacyPackage(placements, selector, exact); legacy != nil {
			return legacy
		}
	}
	for _, placement := range placements {
		if placement.unproven && (opaque || placement.unresolvedBase || selectorsMayOverlap(selector, placement.selector)) {
			return nil
		}
	}
	if opaque || (unresolved && !exact) {
		if exact {
			return live
		}
		return nil
	}
	seenSelected, proven := false, false
	for _, placement := range placements {
		if placement.unresolvedBase || placement.selector != selector {
			continue
		}
		seenSelected = true
		if declaration, ok := joinPackagePlacements([]packagePlacement{placement}); ok && reflect.DeepEqual(declaration, live) {
			proven = true
			break
		}
	}
	if !proven {
		if exact && (!seenSelected || unresolved) {
			return live
		}
		return nil
	}
	if exact {
		var selected []packagePlacement
		for _, placement := range placements {
			if !placement.unresolvedBase && placement.selector != "" && execution.MatchBase(placement.selector, selector) {
				selected = append(selected, placement)
			}
		}
		block, _ := joinPackagePlacements(selected)
		return block
	}
	bySelector := make(map[string][]packagePlacement)
	for _, placement := range placements {
		if selectorsMayOverlap(selector, placement.selector) {
			bySelector[placement.selector] = append(bySelector[placement.selector], placement)
		}
	}
	selected, ok := joinPackagePlacements(bySelector[selector])
	if !ok || hasLegacyPackage(selected) {
		return selected
	}
	for alternate, group := range bySelector {
		if alternate == selector {
			continue
		}
		other, ok := joinPackagePlacements(group)
		if !ok || !reflect.DeepEqual(selected, other) {
			return nil
		}
	}
	return selected
}

func knownLegacyPackage(placements []packagePlacement, selector string, exact bool) *packages.Declaration {
	for _, placement := range placements {
		if placement.unresolvedBase || placement.selector == "" {
			continue
		}
		if placement.selector != selector && !(exact && execution.MatchBase(placement.selector, selector)) {
			continue
		}
		for _, scope := range placement.scopes {
			if hasLegacyPackage(scope) {
				return scope
			}
		}
	}
	return nil
}

func joinPackagePlacements(placements []packagePlacement) (*packages.Declaration, bool) {
	var refs []string
	var python *packages.Python
	conflict := false
	seen := make(map[*packages.Declaration]bool)
	for _, placement := range placements {
		var setting *packages.Python
		for _, scope := range placement.scopes {
			if scope == nil {
				continue
			}
			if !seen[scope] {
				refs = append(refs, scope.Packages...)
				seen[scope] = true
			}
			if scope.Python != nil {
				setting = scope.Python
			}
		}
		if setting != nil {
			conflict = conflict || (python != nil && !reflect.DeepEqual(python, setting))
			python = setting
		}
	}
	declaration := execution.LiteralPackages(execution.Requirements{Packages: refs, Python: python})
	if conflict && !hasLegacyPackage(declaration) {
		return nil, false
	}
	return declaration, true
}

func selectorsMayOverlap(first, second string) bool {
	if first == "" || second == "" {
		return true
	}
	firstPrefix, _, firstPattern := strings.Cut(first, "*")
	secondPrefix, _, secondPattern := strings.Cut(second, "*")
	if !firstPattern {
		return execution.MatchBase(second, first)
	}
	if !secondPattern {
		return execution.MatchBase(first, second)
	}
	return strings.HasPrefix(firstPrefix, secondPrefix) || strings.HasPrefix(secondPrefix, firstPrefix)
}

func (s *executionSession) packagePlacements(progress []workflow.PackageAdviceStep) ([]packagePlacement, bool) {
	if progress == nil {
		progress = []workflow.PackageAdviceStep{}
	}
	var placements []packagePlacement
	opaque := false
	recipeLiteral := s.adviceRecipe.LiteralPackages()
	root := packagePlacement{
		selector: packageSelector(s.base.Base),
		scopes:   []*packages.Declaration{recipeLiteral, s.jobLiteral},
		unproven: recipeLiteral == nil && execution.LiteralPackages(s.base) != nil,
	}
	if s.adviceBranch != nil {
		if s.adviceBranch.ExecutionNeeds.Base != nil {
			root.selector = packageSelector(s.adviceBranch.ExecutionNeeds.Base)
		}
		for _, tool := range s.adviceBranch.ToolScopes {
			root.unproven = root.unproven || (tool.Literal == nil && (len(tool.Packages) > 0 || tool.Python != nil))
			root.scopes = append(root.scopes, tool.Literal)
		}
	}
	enter := func(path packagePlacement, meta recipe.NodeMetadata) (packagePlacement, bool) {
		path.scopes = slices.Clone(path.scopes)
		changesOverride := false
		if meta.Internal != nil && meta.Internal.Inline != nil {
			inline := meta.Internal.Inline
			if inline.Execution != nil && inline.Execution.Base != nil {
				path.inlineBase = inline.Execution.Base
				path.uncertainOverride = false
				changesOverride = true
			}
			if inline.LiteralPackages == nil && inline.Execution != nil && execution.LiteralPackages(*inline.Execution) != nil {
				path.unproven = true
			}
			path.scopes = append(path.scopes, inline.LiteralPackages)
		}
		if needs := meta.ExecutionNeeds; needs != nil {
			if needs.Base != nil {
				literal, ok := needs.Base.(string)
				if ok && literal != "" && !strings.Contains(literal, "{{") {
					path.selector = packageSelector(&literal)
					path.unresolvedBase = false
				} else {
					path.unresolvedBase = true
				}
			}
			path.scopes = append(path.scopes, execution.LiteralPackages(execution.Requirements{Packages: needs.Packages, Python: needs.Python}))
		}
		return path, changesOverride
	}
	add := func(path packagePlacement, progress []workflow.PackageAdviceStep) {
		override := s.overrides.Base
		if path.inlineBase != nil {
			override = path.inlineBase
		}
		if path.uncertainOverride {
			path.unresolvedBase = true
		} else if override != nil {
			path.selector = packageSelector(override)
			path.unresolvedBase = false
		}
		path.active = progress != nil && len(progress) == 0
		placements = append(placements, path)
	}
	var walk func(recipe.Node, packagePlacement, []workflow.PackageAdviceStep, bool) bool
	sequence := func(nodes []recipe.Node, path packagePlacement, progress []workflow.PackageAdviceStep, revisit bool) bool {
		changesOverride := false
		for index, child := range nodes {
			var childProgress []workflow.PackageAdviceStep
			if len(progress) > 0 && progress[0].State == "" {
				if index < progress[0].SequenceIndex && !revisit {
					continue
				}
				if index == progress[0].SequenceIndex {
					childProgress = progress[1:]
				}
			}
			if walk(child, path, childProgress, revisit) {
				changesOverride = true
				path.uncertainOverride = true
			}
		}
		return changesOverride
	}
	states := func(stateMap *recipe.StateMap, catches []recipe.CatchClause, path packagePlacement, progress []workflow.PackageAdviceStep, revisit bool) bool {
		if stateMap == nil {
			return false
		}
		var current string
		var currentProgress []workflow.PackageAdviceStep
		if len(progress) > 0 {
			current = progress[0].State
			currentProgress = progress[1:]
		}
		future := futurePackageStates(stateMap, catches, current, currentProgress, revisit)
		changesOverride := false
		for _, name := range slices.Sorted(maps.Keys(stateMap.States)) {
			var childProgress []workflow.PackageAdviceStep
			if name == current {
				childProgress = currentProgress
			} else if !future[name] {
				continue
			}
			body := stateMap.States[name].Node
			if _, nested := body.NodeImpl.(*recipe.NodeState); nested && len(body.GetMetadata().Catch) > 0 {
				body = nodeWithoutPolicy(body)
			}
			changesOverride = walk(body, path, childProgress, future[name]) || changesOverride
		}
		opaque = opaque || changesOverride
		return changesOverride
	}
	walk = func(node recipe.Node, path packagePlacement, progress []workflow.PackageAdviceStep, revisit bool) bool {
		if node.NodeImpl == nil {
			return false
		}
		meta := node.GetMetadata()
		path, changesOverride := enter(path, meta)
		switch typed := node.NodeImpl.(type) {
		case *recipe.NodeSequence:
			return sequence(typed.Sequence, path, progress, revisit) || changesOverride
		case *recipe.NodeState:
			return states(typed.States, meta.Catch, path, progress, revisit) || changesOverride
		case *recipe.NodeInclude, *recipe.NodeShared:
			opaque = true
			return true
		default:
			add(path, progress)
			return changesOverride
		}
	}
	meta := s.adviceRecipe.GetMetadata().NodeMetadata
	root, _ = enter(root, meta)
	switch typed := s.adviceRecipe.RecipeImpl.(type) {
	case *recipe.RecipeSequence:
		sequence(typed.Sequence, root, progress, false)
	case *recipe.RecipeState:
		states(typed.States, meta.Catch, root, progress, false)
	default:
		add(root, progress)
	}
	return placements, opaque
}

func futurePackageStates(stateMap *recipe.StateMap, catches []recipe.CatchClause, current string, progress []workflow.PackageAdviceStep, revisit bool) map[string]bool {
	future := make(map[string]bool)
	var visit func(string)
	var follow func(recipe.State, []workflow.PackageAdviceStep)
	visit = func(name string) {
		state, exists := stateMap.States[name]
		if exists && !future[name] {
			future[name] = true
			follow(state, nil)
		}
	}
	follow = func(state recipe.State, progress []workflow.PackageAdviceStep) {
		for _, transition := range state.Transitions {
			visit(transition.To)
		}
		for _, clause := range catches {
			visit(clause.To)
		}
		if _, nested := state.NodeImpl.(*recipe.NodeState); nested {
			for _, clause := range state.GetMetadata().Catch {
				visit(clause.To)
			}
			return
		}
		if packageCatchRoutes(state.Node, progress, visit) {
			for name := range stateMap.States {
				visit(name)
			}
		}
	}
	if current != "" {
		follow(stateMap.States[current], progress)
	}
	if current == "" || revisit {
		for _, transition := range stateMap.Initial.Transitions() {
			visit(transition.To)
		}
	}
	return future
}

func packageCatchRoutes(node recipe.Node, progress []workflow.PackageAdviceStep, visit func(string)) (opaque bool) {
	switch typed := node.NodeImpl.(type) {
	case nil, *recipe.NodeState:
		return false
	case *recipe.NodeInclude, *recipe.NodeShared:
		return true
	case *recipe.NodeSequence:
		for index, child := range typed.Sequence {
			var childProgress []workflow.PackageAdviceStep
			if len(progress) > 0 && progress[0].State == "" {
				if index < progress[0].SequenceIndex {
					continue
				}
				if index == progress[0].SequenceIndex {
					childProgress = progress[1:]
				}
			}
			opaque = packageCatchRoutes(child, childProgress, visit) || opaque
		}
	}
	for _, clause := range node.GetMetadata().Catch {
		visit(clause.To)
	}
	return opaque
}
