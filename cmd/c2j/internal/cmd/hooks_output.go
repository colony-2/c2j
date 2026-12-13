package cmd

import (
	"encoding/json"
	"fmt"
	"io"
	"sort"
	"strings"

	"github.com/colony-2/c2j/pkg/hookpolicy"
)

const hookPolicyNote = "Cell-local policies are available in this editor; they require a separate worker rollout before they affect execution."

type hookPolicyReadOutput struct {
	hookpolicy.PolicyView
	Hooks map[string]hookpolicy.EffectiveEntry `json:"hooks"`
}

func writeHookPolicies(writer io.Writer, view hookpolicy.PolicyView, hook string, jsonOutput bool) error {
	entries, err := view.Entries(hook)
	if err != nil {
		return err
	}
	if jsonOutput {
		return json.NewEncoder(writer).Encode(hookPolicyReadOutput{PolicyView: view, Hooks: entries})
	}
	var out strings.Builder
	fmt.Fprintf(&out, "Tenant: %s\n", view.Tenant.TenantID)
	appendStoredPolicy(&out, view.Tenant)
	if view.Cell != nil {
		appendStoredPolicy(&out, *view.Cell)
	}
	out.WriteString("\nEffective hook policies:\n")
	appendHookPolicies(&out, entries)
	fmt.Fprintf(&out, "\n%s\n", hookPolicyNote)
	_, err = io.WriteString(writer, out.String())
	return err
}

func writeHookEdit(writer io.Writer, snapshot hookpolicy.PolicySnapshot, operation, hook string, jsonOutput bool) error {
	if jsonOutput {
		return json.NewEncoder(writer).Encode(map[string]any{"operation": operation, "snapshot": snapshot})
	}
	var out strings.Builder
	switch operation {
	case "add", "remove", "set":
		out.WriteString("Updated hook permissions.\n")
	case "clear":
		out.WriteString("Cleared hook permissions (explicit deny).\n")
	case "inherit":
		out.WriteString("Removed local hook entry; it now inherits tenant defaults.\n")
	}
	fmt.Fprintf(&out, "Tenant: %s\n", snapshot.TenantID)
	appendStoredPolicy(&out, snapshot)
	if operation != "inherit" {
		document, err := snapshot.Document()
		if err != nil {
			return err
		}
		source := "tenant"
		if snapshot.CellID != "" {
			source = "cell"
		}
		appendHookPolicies(&out, map[string]hookpolicy.EffectiveEntry{hook: {Effective: document.Hooks[hook], Source: source}})
	}
	fmt.Fprintf(&out, "\n%s\n", hookPolicyNote)
	_, err := io.WriteString(writer, out.String())
	return err
}

func writeAllHookPolicies(writer io.Writer, tenant hookpolicy.PolicySnapshot, cells []hookpolicy.PolicySnapshot, jsonOutput bool) error {
	sort.Slice(cells, func(i, j int) bool { return cells[i].CellID < cells[j].CellID })
	if jsonOutput {
		return json.NewEncoder(writer).Encode(map[string]any{"tenant": tenant, "cells": cells})
	}
	var out strings.Builder
	fmt.Fprintf(&out, "Tenant: %s\n", tenant.TenantID)
	if tenant.Value == nil && len(cells) == 0 {
		out.WriteString("No hook policies configured.\n")
	}
	appendStoredPolicy(&out, tenant)
	for _, snapshot := range cells {
		appendStoredPolicy(&out, snapshot)
	}
	fmt.Fprintf(&out, "\n%s\n", hookPolicyNote)
	_, err := io.WriteString(writer, out.String())
	return err
}

func appendStoredPolicy(out *strings.Builder, snapshot hookpolicy.PolicySnapshot) {
	if snapshot.CellID == "" {
		out.WriteString("Tenant defaults\n")
	} else {
		fmt.Fprintf(out, "Cell ID: %s\n", snapshot.CellID)
	}
	fmt.Fprintf(out, "  Revision: %s\n", snapshot.Revision)
	if snapshot.Value == nil {
		out.WriteString("  Stored policy: absent\n")
	} else {
		fmt.Fprintf(out, "  Stored policy: %s\n", snapshot.Value)
	}
}

func appendHookPolicies(out *strings.Builder, entries map[string]hookpolicy.EffectiveEntry) {
	if len(entries) == 0 {
		out.WriteString("No hook entries configured.\n")
		return
	}
	paths := make([]string, 0, len(entries))
	for path := range entries {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		view := entries[path]
		source := map[string]string{"tenant": "tenant default", "cell": "cell override", "none": "none (no grants)"}[view.Source]
		fmt.Fprintf(out, "\nHook: %s\n  Source: %s\n", path, source)
		entry := view.Effective
		var secrets []string
		submit := false
		if entry.Perms.JobDB != nil {
			secrets = append(secrets, entry.Perms.JobDB.Secrets.Resolve...)
			submit = entry.Perms.JobDB.Jobs.Submit
		}
		sort.Strings(secrets)
		if len(secrets) == 0 {
			out.WriteString("  Secret resolution: none\n")
		} else {
			out.WriteString("  Secret resolution:\n")
			for _, name := range secrets {
				fmt.Fprintf(out, "    %s (trust: %s)\n", name, hookTrustLabel(entry.Trust.Secrets[name]))
			}
		}
		if submit && entry.Trust.Submit != nil {
			fmt.Fprintf(out, "  Submit jobs: allowed (trust: %s)\n", hookTrustLabel(*entry.Trust.Submit))
		} else {
			out.WriteString("  Submit jobs: denied\n")
		}
		if entry.Perms.JobDB != nil && entry.Perms.JobDB.Cells.Create && entry.Trust.CreateCells != nil {
			fmt.Fprintf(out, "  Create cells: allowed (trust: %s)\n", hookTrustLabel(*entry.Trust.CreateCells))
			if names := entry.Perms.JobDB.Cells.CellNames; names != nil {
				fmt.Fprintf(out, "    Names: %s\n", strings.Join(names, ", "))
			}
		} else {
			out.WriteString("  Create cells: denied\n")
		}
		if entry.Perms.Limit == nil || entry.Perms.Limit.JobDB == nil {
			out.WriteString("  Limits: no additional limit\n")
		} else {
			limit := entry.Perms.Limit.JobDB
			names := append([]string(nil), limit.Secrets.Resolve...)
			sort.Strings(names)
			label := "none"
			if len(names) > 0 {
				label = strings.Join(names, ", ")
			}
			jobs := "denied"
			if limit.Jobs.Submit {
				jobs = "allowed"
			}
			fmt.Fprintf(out, "  Limits:\n    Secret resolution: %s\n    Submit jobs: %s\n", label, jobs)
			cells := "denied"
			if limit.Cells.Create {
				cells = "allowed"
				if limit.Cells.CellNames != nil {
					cells += " (" + strings.Join(limit.Cells.CellNames, ", ") + ")"
				}
			}
			fmt.Fprintf(out, "    Create cells: %s\n", cells)
		}
	}
}

func hookTrustLabel(trust hookpolicy.Trust) string {
	if trust.Mode == "commit" {
		return "candidate commit " + trust.Commit
	}
	return "candidate code"
}
