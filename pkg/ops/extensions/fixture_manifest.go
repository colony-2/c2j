package extensions

import (
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/colony-2/c2j/internal/preparedtest"
)

func ValidateFixtureSelector(selector string) error {
	parsed, err := parseGitOpSelector(selector)
	if err != nil {
		return err
	}
	_, hexErr := hex.DecodeString(parsed.Ref)
	if len(parsed.Ref) != 40 || hexErr != nil || strings.TrimSpace(selector) != selector || !strings.HasSuffix(selector, "@"+parsed.Ref) {
		return fmt.Errorf("extension manifest binding requires an exact Git selector with a full hexadecimal commit")
	}
	return nil
}

func ResolveFixtureManifest(selector string, manifest preparedtest.Manifest) (*ResolvedOp, error) {
	if err := ValidateFixtureSelector(selector); err != nil {
		return nil, err
	}
	return decodeResolvedOp(selector, "fixture:"+manifest.Path, "", "", "", manifest.Path, manifest.Data, true)
}
