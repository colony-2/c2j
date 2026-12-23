package recipe

import (
	"fmt"

	packages "github.com/colony-2/c2j-packages"
	"github.com/colony-2/c2j/pkg/execution"
	yamlv3 "gopkg.in/yaml.v3"
)

type RecipeImpl interface {
	preserveNullStatus(map[string]any)
	isRecipe()
	GetMetadata() RecipeMetadata
}

type Recipe struct {
	RecipeImpl
	literalPackages      *packages.Declaration
	literalPackageSource bool
}

type RecipeProvider interface {
	GetRecipe(name string) (*Recipe, error)
}

func (r Recipe) GetMetdata() RecipeMetadata {
	switch t := r.RecipeImpl.(type) {
	case *RecipeState:
		return t.RecipeMetadata
	case *RecipeSequence:
		return t.RecipeMetadata
	case *RecipeParallel:
		return t.RecipeMetadata
	case *RecipeOp:
		return t.RecipeMetadata
	case *RecipeChildGroup:
		return t.RecipeMetadata
	default:
		panic("invalid recipe type")
	}
}

const literalPackageSourceComment = "# c2j: literal package declarations"

func (n *Recipe) MarshalYAML() (interface{}, error) {
	if !n.literalPackageSource || n.literalPackages == nil {
		return n.RecipeImpl, nil
	}
	var root yamlv3.Node
	if err := root.Encode(n.RecipeImpl); err != nil {
		return nil, err
	}
	for index := 0; index < len(root.Content); index += 2 {
		if root.Content[index].Value == "execution" {
			requirements := root.Content[index+1]
			root.Content[index].HeadComment = literalPackageSourceComment
			for field := 0; field < len(requirements.Content); field += 2 {
				if requirements.Content[field].Value == "packages" {
					if err := requirements.Content[field+1].Encode(n.literalPackages.Packages); err != nil {
						return nil, err
					}
					break
				}
			}
			break
		}
	}
	return &root, nil
}

func (n Recipe) LiteralPackages() *packages.Declaration {
	if !n.literalPackageSource || n.literalPackages == nil {
		return nil
	}
	return &packages.Declaration{Packages: append([]string(nil), n.literalPackages.Packages...), Python: n.literalPackages.Python.Clone()}
}

func (n Recipe) WithImplementation(implementation RecipeImpl) Recipe {
	n.RecipeImpl = implementation
	return n
}

func (n *Recipe) UnmarshalYAML(node *yamlv3.Node) error {
	if err := validateSchemaVersionField(node); err != nil {
		return err
	}
	if err := validateWorkspaceField(node); err != nil {
		return err
	}
	var raw map[string]interface{}
	if err := node.Decode(&raw); err != nil {
		return err
	}
	if err := validateParallelDiscriminator(raw); err != nil {
		return err
	}

	var impl RecipeImpl
	switch {
	case raw["state"] != nil:
		impl = &RecipeState{}
	case raw["sequence"] != nil:
		impl = &RecipeSequence{}
	case raw["parallel"] != nil:
		impl = &RecipeParallel{}
	case raw["op"] != nil:
		impl = &RecipeOp{}
	case raw["child_group"] != nil:
		impl = &RecipeChildGroup{}
	default:
		// update to include line/col

		return fmt.Errorf("root node must either be an op, sequence, state, child_group, or parallel at %d:%d", node.Line, node.Column)
	}

	_, isOp := impl.(*RecipeOp)
	if err := checkOptionalInputsField(raw, isOp); err != nil {
		return fmt.Errorf("%w at %d:%d", err, node.Line, node.Column)
	}

	// Second pass: decode into concrete type
	if err := node.Decode(impl); err != nil {
		return err
	}
	impl.preserveNullStatus(raw)
	if err := decodeGitProfile(node, impl); err != nil {
		return err
	}
	if err := decodePerms(node, impl); err != nil {
		return err
	}

	if op, ok := impl.(*RecipeOp); ok {
		if err := CheckOptionalOpInputs(op.Op, op.NodeMetadata); err != nil {
			return fmt.Errorf("%w at %d:%d", err, node.Line, node.Column)
		}
		err := checkOpInputs(op.Op, op.Inputs, node.Line, node.Column)
		if err != nil {
			return err
		}
	}

	n.RecipeImpl = impl
	n.literalPackages = nil
	n.literalPackageSource = false
	var literal struct {
		Execution *struct {
			Packages []string         `yaml:"packages"`
			Python   *packages.Python `yaml:"python"`
		} `yaml:"execution"`
	}
	if err := node.Decode(&literal); err != nil {
		return err
	}
	if declaration := literal.Execution; declaration != nil {
		n.literalPackages = execution.LiteralPackages(execution.Requirements{Packages: declaration.Packages, Python: declaration.Python})
	}
	if n.literalPackages != nil {
		for index := 0; index < len(node.Content); index += 2 {
			if key := node.Content[index]; key.Value == "execution" {
				n.literalPackageSource = key.HeadComment == literalPackageSourceComment
				break
			}
		}
	}
	if err := n.GetMetadata().SourceHooks.Validate(); err != nil {
		return err
	}
	_, err := CompileInputSchema(n.GetMetdata().SchemaVersion, n.GetMetdata().InputSchema)
	if err != nil {
		return err
	}
	return nil
}

type RecipeMetadata struct {
	SchemaVersion int                     `yaml:"schema_version,omitempty" json:"schema_version,omitempty" jsonschema:"enum=1,enum=2"`
	SourceHooks   HookSource              `yaml:"source_hooks,omitempty" json:"source_hooks,omitempty" jsonschema:"enum=from_base,enum=from_base_with_rebase,enum=from_current"`
	Execution     *execution.Requirements `yaml:"execution,omitempty" json:"execution,omitempty"`
	Version       string                  `yaml:"version"`
	NodeMetadata  `yaml:",inline"`
	Defs          map[string]Node        `yaml:"defs,omitempty"`         // Shared node definitions
	InputSchema   map[string]InputSchema `yaml:"input_schema,omitempty"` // Optional schema for inputs
	Extensions    ExtensionImports       `yaml:"extensions,omitempty"`
}

// HookSource selects code for cell:// hooks, independently of their workspace.
type HookSource string

const (
	HooksFromBase           HookSource = "from_base"
	HooksFromBaseWithRebase HookSource = "from_base_with_rebase"
	HooksFromCurrent        HookSource = "from_current"
)

func (s HookSource) Validate() error {
	switch s {
	case "", HooksFromBase, HooksFromBaseWithRebase, HooksFromCurrent:
		return nil
	default:
		return fmt.Errorf("invalid source_hooks %q: expected from_base, from_base_with_rebase, or from_current", s)
	}
}

type ExtensionImports struct {
	Functions []ExtensionFunctionImport `yaml:"functions,omitempty"`
}

type ExtensionFunctionImport struct {
	Selector string            `yaml:"selector"`
	Include  []string          `yaml:"include,omitempty"`
	Rename   map[string]string `yaml:"rename,omitempty"`
}

func (n RecipeMetadata) ValidateInputShapeAndFillDefaults(data map[string]interface{}) (map[string]interface{}, error) {
	contract, err := CompileInputSchema(n.SchemaVersion, n.InputSchema)
	if err != nil {
		return nil, err
	}
	return contract.ApplyRecipe(data)
}

type RecipeSequence struct {
	RecipeMetadata `yaml:",inline" refer:"true"`
	SequenceData   `yaml:",inline" refer:"true"`
}

func (r *RecipeSequence) GetMetadata() RecipeMetadata {
	return r.RecipeMetadata
}

func (r *RecipeSequence) isRecipe() {}

type RecipeState struct {
	RecipeMetadata   `yaml:",inline" refer:"true"`
	StateMachineData `yaml:",inline" refer:"true"`
}

func (r *RecipeState) GetMetadata() RecipeMetadata {
	return r.RecipeMetadata
}

func (r *RecipeState) isRecipe() {}

type RecipeOp struct {
	RecipeMetadata `yaml:",inline" refer:"true"`
	OpData         `yaml:",inline" refer:"true"`
}

func (r *RecipeOp) GetMetadata() RecipeMetadata {
	return r.RecipeMetadata
}

func (r *RecipeOp) isRecipe() {}
