package execution

import packages "github.com/colony-2/c2j-packages"

// ParsePackage validates only local syntax. Resolution is deferred until use.
func ParsePackage(ref string) (manager, spec string, err error) {
	return packages.ParsePackage(ref)
}

func LiteralPackages(requirements Requirements) *packages.Declaration {
	if len(requirements.Packages) == 0 && requirements.Python == nil {
		return nil
	}
	return &packages.Declaration{Packages: append([]string(nil), requirements.Packages...), Python: requirements.Python.Clone()}
}

func AppendLiteralPackages(base, next *packages.Declaration) *packages.Declaration {
	var result Requirements
	if base != nil {
		result.Packages = append(result.Packages, base.Packages...)
		result.Python = base.Python
	}
	if next != nil {
		result.Packages = append(result.Packages, next.Packages...)
		result.Python = ChoosePython(result.Python, next.Python)
	}
	return LiteralPackages(result)
}

func mergePackages(base, override []string) []string {
	var result []string
	seen := map[string]bool{}
	for _, list := range [][]string{base, override} {
		for _, ref := range list {
			if !seen[ref] {
				result = append(result, ref)
				seen[ref] = true
			}
		}
	}
	return result
}
