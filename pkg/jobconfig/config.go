package jobconfig

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"

	"github.com/colony-2/c2j/pkg/configuration"
	"github.com/colony-2/c2j/pkg/objects"
	"github.com/colony-2/c2j/pkg/secrets"
	"github.com/colony-2/jobdb/pkg/jobdb"
	baseconfig "github.com/colony-2/jobdb/pkg/jobdb/configuration"
)

const OpType = "job_config_set"

type Values map[string]json.RawMessage

type Change struct {
	Set    Values   `json:"set,omitempty"`
	Remove []string `json:"remove,omitempty"`
}

type RestartPayload struct {
	Version int             `json:"job_config_version"`
	Config  Values          `json:"config"`
	Patch   json.RawMessage `json:"patch,omitempty"`
}

type State struct{ values Values }

func Parse(raw string) (Values, error) {
	var values Values
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return nil, fmt.Errorf("job config must be a JSON object: %w", err)
	}
	if values == nil {
		return nil, fmt.Errorf("job config must be a JSON object")
	}
	return values, values.Validate()
}

func (values Values) Validate() error {
	for name, raw := range values {
		if err := validateName(name); err != nil {
			return err
		}
		if err := baseconfig.ValidateValue(raw, jobdb.ConfigurationLimits{}); err != nil {
			return fmt.Errorf("job config %q: %w", name, err)
		}
		var value any
		if err := json.Unmarshal(raw, &value); err != nil {
			return fmt.Errorf("job config %q: %w", name, err)
		}
		refs, err := objects.Collect(value)
		if configuration.Contains(value) || secrets.Contains(value) || err != nil || len(refs) > 0 {
			return fmt.Errorf("job config %q contains a reserved reference", name)
		}
	}
	return nil
}

func validateName(name string) error {
	if err := baseconfig.ValidateName(name, jobdb.ConfigurationLimits{}); err != nil {
		return err
	}
	if strings.HasPrefix(name, "_") {
		return fmt.Errorf("job config key %q is reserved", name)
	}
	for _, prefix := range []string{"c2j", "jobdb", "worker", "permissions", "secrets", "execution", "git_profiles", "hook_policy"} {
		if name == prefix || strings.HasPrefix(name, prefix+".") || strings.HasPrefix(name, prefix+"_") {
			return fmt.Errorf("job config key %q is reserved", name)
		}
	}
	return nil
}

func (change Change) Validate() error {
	if len(change.Set)+len(change.Remove) == 0 {
		return fmt.Errorf("job_config_set requires at least one key in set or remove")
	}
	if err := change.Set.Validate(); err != nil {
		return err
	}
	seen := make(map[string]bool, len(change.Remove))
	for _, name := range change.Remove {
		if err := validateName(name); err != nil {
			return err
		}
		if seen[name] || change.Set[name] != nil {
			return fmt.Errorf("job config change repeats key %q", name)
		}
		seen[name] = true
	}
	return nil
}

func (state *State) Apply(change Change) {
	if len(change.Set) > 0 && state.values == nil {
		state.values = make(Values)
	}
	maps.Copy(state.values, change.Set)
	for _, name := range change.Remove {
		delete(state.values, name)
	}
}

func (state *State) Snapshot() Values {
	if state == nil {
		return nil
	}
	return maps.Clone(state.values)
}

func (values Values) Overlay(fetch configuration.Fetch) configuration.Fetch {
	if len(values) == 0 {
		return fetch
	}
	return func(ctx context.Context) (jobdb.ConfigurationSnapshot, error) {
		snapshot, err := fetch(ctx)
		if err != nil {
			return snapshot, err
		}
		merged := make(map[string]json.RawMessage, len(snapshot.Values)+len(values))
		maps.Copy(merged, snapshot.Values)
		maps.Copy(merged, values)
		snapshot.Values = merged
		return snapshot, nil
	}
}
