package execution

import (
	packages "github.com/colony-2/c2j-packages"
	"gopkg.in/yaml.v3"
)

type Python = packages.Python

func ChoosePython(base, override *Python) *Python {
	if override != nil {
		return override.Clone()
	}
	return base.Clone()
}

func ValidatePythonYAML(node *yaml.Node) error {
	var request Python
	return request.UnmarshalYAML(node)
}

func ValidatePythonField(raw []byte) error {
	var doc yaml.Node
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return err
	}
	if len(doc.Content) == 0 || doc.Content[0].Kind != yaml.MappingNode {
		return nil
	}
	node := doc.Content[0]
	for index := 0; index < len(node.Content); index += 2 {
		if node.Content[index].Value == "python" {
			return ValidatePythonYAML(node.Content[index+1])
		}
	}
	return nil
}
