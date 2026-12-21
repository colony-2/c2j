package recipetest

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/colony-2/c2j/internal/preparedtest"
	coreops "github.com/colony-2/c2j/pkg/ops"
	extops "github.com/colony-2/c2j/pkg/ops/extensions"
	"github.com/stretchr/testify/require"
)

const fixtureCommit = "1234567890abcdef1234567890abcdef12345678"

func TestNativeExtensionManifestBinding(t *testing.T) {
	withRegisteredCoreOps(t, extops.GetExecutionOp())
	root := t.TempDir()
	const manifestPath = "ask/op.yaml"
	providerMarker := filepath.Join(root, "provider-launched")
	gitMarker := filepath.Join(root, "fetch-attempted")
	selector := "git+file://" + filepath.ToSlash(filepath.Join(root, "not-a-remote.git")) + "//ask@" + fixtureCommit
	manifest := fmt.Sprintf(`name: fixture-ask
shell: sh
run: %q
input_schema:
  type: object
  required: [question, api_key, instructions]
  properties:
    question: {type: string}
    marker: {type: string, default: prepared-default}
    instructions: {type: object, x-c2j-artifact-file: true}
    api_key: {type: string, x-secret: true, default: '${{ context.secrets.api_key }}'}
output_schema:
  type: object
  required: [answer]
  properties:
    answer: {type: string}
`, fmt.Sprintf("touch %q; exit 99", providerMarker))
	require.NoError(t, os.Mkdir(filepath.Join(root, "ask"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(root, manifestPath), []byte(manifest), 0600))
	instructions := filepath.Join(root, "instructions.txt")
	require.NoError(t, os.WriteFile(instructions, []byte("staged fixture contents"), 0600))
	git, err := exec.LookPath("git")
	require.NoError(t, err)
	bin := t.TempDir()
	script := fmt.Sprintf(`#!/bin/sh
case " $* " in
  *" fetch --depth=1 origin %s "*) touch %q ;;
esac
exec %q "$@"
`, fixtureCommit, gitMarker, git)
	require.NoError(t, os.WriteFile(filepath.Join(bin, "git"), []byte(script), 0700))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	for _, test := range []struct {
		name, wantError string
		change          func(*Case, *string, *string)
		wantCalls       int
	}{
		{name: "mock", wantCalls: 1},
		{name: "missing key", wantError: "required secret unavailable", change: func(c *Case, _, _ *string) { c.Runtime.Secrets = nil }},
		{name: "invalid input", wantError: "at '/question': got array, want string", change: func(_ *Case, question, _ *string) { *question = "[bad]" }},
		{name: "missing artifact", wantError: "inputs.instructions", wantCalls: 1, change: func(_ *Case, _, artifact *string) { *artifact += ".missing" }},
		{name: "invalid output", wantError: "output failed schema validation", wantCalls: 1, change: func(c *Case, _, _ *string) {
			c.Mocks.Ops[0].Behavior.Outputs["answer"] = 42
		}},
		{name: "provider error", wantError: "scripted provider error", wantCalls: 1, change: func(c *Case, _, _ *string) {
			c.Mocks.Ops[0].Behavior = MockBehavior{Mode: "fail", Error: &TestError{Message: "scripted provider error"}}
		}},
		{name: "passthrough", wantError: `mock mode "passthrough" is not allowed`, wantCalls: 1, change: func(c *Case, _, _ *string) {
			c.Mocks.Ops[0].Behavior = MockBehavior{Mode: "passthrough"}
		}},
		{name: "selector mismatch", wantError: "no runtime fixture for extension_execution", wantCalls: 1, change: func(c *Case, _, _ *string) {
			c.Mocks.Ops[0].Match.Selector = strings.Replace(selector, "//ask@", "//other@", 1)
		}},
		{name: "invalid manifest", wantError: "stat extension manifest fixture", change: func(c *Case, _, _ *string) {
			c.Runtime.ExtensionManifests[selector] = "missing/op.yaml"
		}},
		{name: "prepared barrier", wantCalls: 1, change: func(c *Case, _, _ *string) {
			c.Mocks.Ops = nil
			c.Runtime.Backend = "sqlite"
			c.Runtime.Controls = &RuntimeControls{
				Barriers: []PreparedBarrier{{ID: "answer", Match: PreparedMatch{Selector: selector, NodePath: "binding/ask", Cell: "root", Occurrence: 1, Attempt: 1}, Stdout: `{"output":{"answer":"ready"}}`}},
				Actions:  []ControlAction{{On: "answer.entered", Do: "release"}},
			}
		}},
		{name: "unbound", wantError: "fetch git commit", change: func(c *Case, _, _ *string) { c.Runtime.ExtensionManifests = nil }},
	} {
		t.Run(test.name, func(t *testing.T) {
			c := Case{ID: "bound", Type: "integration_case", Runtime: &RuntimeCase{
				Secrets:            map[string]string{"api_key": "fake-key-not-for-reports"},
				ExtensionManifests: map[string]string{selector: manifestPath},
			}, Mocks: Mocks{Ops: []OpMock{{Match: OpMockMatch{Selector: selector}, Behavior: MockBehavior{
				Mode: "return", Outputs: map[string]any{"answer": "ready"}, Artifacts: map[string]string{"receipt.txt": "receipt"},
			}}}}}
			if test.name == "mock" {
				c.Assertions = []Assertion{{Type: "artifact_exists", Path: "receipt.txt"}}
			}
			question, artifact := "hello", instructions
			if test.change != nil {
				test.change(&c, &question, &artifact)
			}
			recipe := fmt.Sprintf(`id: binding
perms: {jobdb: {secrets: {resolve: [api_key]}}}
sequence:
- id: ask
  op: %q
  inputs:
    question: %s
    instructions: {kind: external, name: instructions.txt, external: {url: %q}}
outputs:
  answer: '${{ sequence.ask.outputs.answer }}'
`, selector, question, "file://"+filepath.ToSlash(artifact))
			result := RunCase(context.Background(), HarnessOptions{FixtureRoot: root, WorkRoot: t.TempDir()}, "extension-fixture", TargetRecipe{Mode: "inline_recipe", Format: "yaml", Content: recipe}, c, ExecutionOptions{Timeout: "20s"})
			require.NoFileExists(t, providerMarker)
			if test.name == "unbound" {
				require.FileExists(t, gitMarker)
			} else {
				require.NoFileExists(t, gitMarker)
			}
			if test.name == "invalid manifest" {
				require.Equal(t, "invalid", result.Status, result.FailureReason)
				require.Contains(t, result.FailureReason, test.wantError)
				require.Nil(t, result.Runtime)
				return
			}
			if test.wantError != "" {
				require.Equal(t, "failed", result.Status, result.FailureReason)
				require.Contains(t, result.FailureReason, test.wantError)
			} else {
				require.Equal(t, "passed", result.Status, result.FailureReason)
				require.Equal(t, "ready", result.Outputs["answer"])
			}
			require.NotNil(t, result.Runtime)
			var calls []OpCall
			for _, call := range result.Runtime.Calls {
				if call.Op == "extension_execution" {
					calls = append(calls, call)
				}
			}
			require.Len(t, calls, test.wantCalls)
			if test.name == "mock" {
				require.Equal(t, selector, calls[0].Inputs["selector"])
				require.Equal(t, "prepared-default", calls[0].Inputs["inputs"].(map[string]any)["marker"])
			}
			var fixtureReturns int
			for _, event := range result.Runtime.Events {
				if event.Kind == "fixture_return" && event.NodePath == "binding/ask" {
					fixtureReturns++
				}
			}
			wantReturns := 0
			if test.name == "mock" || test.name == "invalid output" || test.name == "provider error" {
				wantReturns = 1
			}
			require.Equal(t, wantReturns, fixtureReturns)
			if test.name == "prepared barrier" {
				entry := result.Runtime.Controls.Events[0]
				require.Equal(t, selector, entry.Selector)
				require.Equal(t, "fixture:"+manifestPath, entry.ResolvedSelector)
				descriptor, ok := entry.Inputs["instructions"].(map[string]any)
				require.True(t, ok)
				require.Contains(t, descriptor["path"], "artifact-files-")
			}
			raw, err := json.Marshal(result)
			require.NoError(t, err)
			require.NotContains(t, string(raw), "fake-key-not-for-reports")
		})
	}
}

func TestInvalidExtensionManifestBinding(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(outside, "op.yaml"), []byte(controlManifest), 0600))
	require.NoError(t, os.Symlink(outside, filepath.Join(root, "escape")))
	require.NoError(t, os.Mkdir(filepath.Join(root, "op.yaml"), 0700))
	require.NoError(t, os.Mkdir(filepath.Join(root, "bad"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "bad", "op.yaml"), []byte("output_schema: ["), 0600))
	base := "git+https://fixtures.invalid/ask.git//ask@"
	for _, test := range []struct{ name, selector, path, want string }{
		{"non git", "./ask", "op.yaml", "must start with git+"},
		{"branch", base + "main", "op.yaml", "full hexadecimal commit"},
		{"short", base + "1234567", "op.yaml", "full hexadecimal commit"},
		{"suffix space", base + " " + fixtureCommit, "op.yaml", "exact Git selector"},
		{"absolute", base + fixtureCommit, filepath.Join(outside, "op.yaml"), "suite-relative path"},
		{"parent traversal", base + fixtureCommit, "../op.yaml", "suite-relative path"},
		{"symlink escape", base + fixtureCommit, "escape/op.yaml", "escapes"},
		{"wrong name", base + fixtureCommit, "ask/op.yml", "suite-relative path"},
		{"missing", base + fixtureCommit, "missing/op.yaml", "stat extension manifest"},
		{"directory", base + fixtureCommit, "op.yaml", "regular file"},
		{"malformed", base + fixtureCommit, "bad/op.yaml", "invalid extension manifest fixture"},
	} {
		t.Run(test.name, func(t *testing.T) {
			bindings, issues := loadExtensionManifests(root, &RuntimeCase{ExtensionManifests: map[string]string{test.selector: test.path}})
			require.Empty(t, bindings)
			require.Len(t, issues, 1)
			require.Equal(t, "invalid_extension_manifest", issues[0].Code)
			require.Contains(t, issues[0].Message, test.want)
		})
	}
}

func TestBoundExtensionPreparedExecutionCannotLaunch(t *testing.T) {
	selector := "git+https://fixtures.invalid/ask.git//ask@" + fixtureCommit
	marker := filepath.Join(t.TempDir(), "provider-launched")
	manifest := preparedtest.Manifest{Path: "ask/op.yaml", Data: []byte(strings.Replace(controlManifest, "exit 93", fmt.Sprintf("touch %q", marker), 1))}
	resolved, err := extops.ResolveFixtureManifest(selector, manifest)
	require.NoError(t, err)
	require.Empty(t, resolved.ResolvedCommit)
	ctx := extops.WithPreparedOp(context.Background(), resolved)
	invoke := extops.GetExecutionOp().TaskChain()[0].Invoke
	deps := coreops.NewOpDependenciesBuilder().Build()
	bound := preparedtest.WithManifests(context.Background(), map[string]preparedtest.Manifest{selector: manifest})
	_, err = invoke(deps, bound, map[string]any{"selector": selector})
	require.ErrorContains(t, err, "invoke a bound extension directly")
	for _, local := range []context.Context{ctx, preparedtest.WithCompletion(ctx, func(context.Context, preparedtest.Invocation) ([]byte, bool, error) {
		return nil, false, nil
	})} {
		_, err := invoke(deps, local, map[string]any{"selector": selector})
		require.ErrorContains(t, err, "provider launch is disabled")
		require.NoFileExists(t, marker)
	}
}
