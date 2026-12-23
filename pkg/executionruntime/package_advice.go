package executionruntime

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"

	packages "github.com/colony-2/c2j-packages"
	"github.com/colony-2/c2j/pkg/execution"
	"github.com/colony-2/c2j/pkg/secrets"
	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/colony-2/jobdb/pkg/jobdb/clientpayload"
)

type stagedPackageAdvice struct {
	selector string
	block    *packages.Block
	legacy   bool
	warn     sync.Once
}

func (r *Runtime) StagePackageAdvice(key jobdb.JobKey, base *string, declaration *packages.Declaration) {
	var advice *stagedPackageAdvice
	if declaration != nil {
		block, legacy, err := packages.FromLegacy(*declaration)
		if err == nil {
			advice = &stagedPackageAdvice{selector: adviceSelector(base), block: block, legacy: legacy != nil}
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if current := r.leases[key]; current != nil {
		current.advice = advice
	}
}

func adviceSelector(base *string) string {
	if base == nil || *base == "*" {
		return ""
	}
	return *base
}

func composePackageAdvice(ctx context.Context, raw json.RawMessage, advice *stagedPackageAdvice) (json.RawMessage, bool) {
	var root, namespace map[string]json.RawMessage
	if len(raw) > 0 && json.Unmarshal(raw, &root) != nil {
		return raw, false
	}
	if previous := root["c2j"]; len(previous) > 0 && json.Unmarshal(previous, &namespace) != nil {
		return raw, false
	}
	prior, exists := namespace["package_advice"]
	var replacement json.RawMessage
	if advice != nil {
		demand, err := execution.PayloadDemand(raw)
		if err == nil && demand != nil {
			selector := adviceSelector(demand.Effective.Base)
			if selector == advice.selector || (selector != "" && !strings.Contains(selector, "*") && execution.MatchBase(advice.selector, selector)) {
				if advice.legacy {
					advice.warn.Do(func() {
						slog.WarnContext(ctx, "omitting package advice: selected base uses legacy pnpm", "base", secrets.RedactorFromContext(ctx).Redact(selector))
					})
				} else if advice.block != nil {
					replacement, _ = packages.EncodeAdvice(advice.block)
				}
			}
		}
	}
	if bytes.Equal(prior, replacement) {
		return raw, false
	}
	if root == nil {
		root = map[string]json.RawMessage{}
	}
	if namespace == nil {
		namespace = map[string]json.RawMessage{}
	}
	encode := func() json.RawMessage {
		root["c2j"], _ = json.Marshal(namespace)
		updated, _ := json.Marshal(root)
		return updated
	}
	if len(replacement) > 0 {
		namespace["package_advice"] = replacement
		if updated := encode(); len(updated) <= clientpayload.MaxBytes {
			return updated, true
		}
	}
	if !exists {
		return raw, false
	}
	delete(namespace, "package_advice")
	return encode(), true
}
