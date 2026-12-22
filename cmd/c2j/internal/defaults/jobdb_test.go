package defaults

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestParseJobDBURIRemote(t *testing.T) {
	target, err := ParseJobDBURI("https://jobdb.example.com/acme-prod")
	if err != nil {
		t.Fatalf("ParseJobDBURI(): %v", err)
	}
	if target.RuntimeURL != "https://jobdb.example.com" {
		t.Fatalf("RuntimeURL = %q", target.RuntimeURL)
	}
	if target.TenantID != "acme-prod" {
		t.Fatalf("TenantID = %q", target.TenantID)
	}
	if target.Embedded {
		t.Fatal("Embedded = true, want false")
	}
}

func TestParseJobDBURIRejectsMissingOrNestedTenant(t *testing.T) {
	for _, raw := range []string{
		"https://jobdb.example.com",
		"https://jobdb.example.com/",
		"https://jobdb.example.com/tenant/",
		"https://jobdb.example.com/path/tenant",
		"https://jobdb.example.com/a%2Fb",
		"https://jobdb.example.com/tenant?x=1",
	} {
		t.Run(raw, func(t *testing.T) {
			if _, err := ParseJobDBURI(raw); err == nil {
				t.Fatalf("ParseJobDBURI(%q) succeeded, want error", raw)
			}
		})
	}
}

func TestParseJobDBURIEmbedded(t *testing.T) {
	target, err := ParseJobDBURI(EmbedURL)
	if err != nil {
		t.Fatalf("ParseJobDBURI(): %v", err)
	}
	if target.RuntimeURL != EmbedURL {
		t.Fatalf("RuntimeURL = %q", target.RuntimeURL)
	}
	if target.TenantID != EmbeddedTenantID {
		t.Fatalf("TenantID = %q", target.TenantID)
	}
	if !target.Embedded {
		t.Fatal("Embedded = false, want true")
	}
}

func TestParseJobDBURIRejectsEmbeddedRoot(t *testing.T) {
	if _, err := ParseJobDBURI("embed:///tmp/c2j"); err == nil {
		t.Fatal("ParseJobDBURI(embed root) succeeded, want error")
	}
}

func TestResolveJobDBTargetUsesEnvironment(t *testing.T) {
	t.Setenv(JobDBEnv, "http://localhost:9047/dev")

	target, err := ResolveJobDBTarget(context.Background(), t.TempDir(), "")
	if err != nil {
		t.Fatalf("ResolveJobDBTarget(): %v", err)
	}
	if target.RuntimeURL != "http://localhost:9047" || target.TenantID != "dev" {
		t.Fatalf("target = %#v", target)
	}
}

func TestResolveJobDBTargetUsesProjectConfig(t *testing.T) {
	t.Setenv(JobDBEnv, "")

	root := t.TempDir()
	configPath := filepath.Join(root, ".c2", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	if err := os.WriteFile(configPath, []byte("jobdb: https://jobdb.example.com/acme-prod\n"), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	target, err := ResolveJobDBTarget(context.Background(), root, "")
	if err != nil {
		t.Fatalf("ResolveJobDBTarget(): %v", err)
	}
	if target.RuntimeURL != "https://jobdb.example.com" || target.TenantID != "acme-prod" {
		t.Fatalf("target = %#v", target)
	}
}

func TestProjectCatalogTargetPrecedence(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	configDir := filepath.Join(root, ".c2")
	if err := os.Mkdir(configDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte("jobdb: https://config.example\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ explicit, env, want string }{
		{"https://explicit.example/old-id", "https://env.example", "https://explicit.example"},
		{"embed:///", "https://env.example", "embed:///"},
		{"", "https://env.example", "https://env.example"},
		{"", "", "https://config.example"},
	} {
		t.Setenv(JobDBEnv, test.env)
		target, err := ResolveProjectCatalogTarget(ctx, root, test.explicit)
		if err != nil || target.RuntimeURL != test.want || target.TenantID != "" {
			t.Fatalf("ResolveProjectCatalogTarget(%q, env %q) = %#v, %v; want %q with no scope", test.explicit, test.env, target, err, test.want)
		}
	}
	if _, err := ResolveJobDBTarget(ctx, root, ""); err == nil {
		t.Fatal("ordinary command accepted the bare server URL from config")
	}
}

func TestResolveJobDBTargetUsesEmbeddedProjectConfig(t *testing.T) {
	t.Setenv(JobDBEnv, "")

	root := t.TempDir()
	configPath := filepath.Join(root, ".c2", "config.yaml")
	if err := os.MkdirAll(filepath.Dir(configPath), 0o755); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	if err := os.WriteFile(configPath, []byte("jobdb: embed:///\n"), 0o644); err != nil {
		t.Fatalf("write config: %v", err)
	}

	target, err := ResolveJobDBTarget(context.Background(), root, "")
	if err != nil {
		t.Fatalf("ResolveJobDBTarget(): %v", err)
	}
	if !target.Embedded || target.RuntimeURL != EmbedURL || target.TenantID != EmbeddedTenantID {
		t.Fatalf("target = %#v", target)
	}
}

func TestResolveExactJobDBTargetPreservesPrecedenceAndLegacyTargets(testRun *testing.T) {
	root := testRun.TempDir()
	configDir := filepath.Join(root, ".c2")
	if err := os.Mkdir(configDir, 0o700); err != nil {
		testRun.Fatal(err)
	}
	for _, test := range []struct {
		name, explicit, env, config, tenant string
		rejectExact                         bool
	}{
		{"explicit wins", "https://jobdb.example/flag", "https://jobdb.example/env%20", "jobdb: https://jobdb.example/config%20\n", "flag", false},
		{"environment wins", "", "https://jobdb.example/env", "jobdb: https://jobdb.example/config%20\n", "env", false},
		{"project command accepts line terminator", "", "", "jobdb: {command: 'echo https://jobdb.example/config'}\n", "config", false},
		{"legacy explicit trims", "https://jobdb.example/flag%20", "https://jobdb.example/env", "", "flag", true},
		{"legacy environment trims", "", "https://jobdb.example/env ", "", "env", true},
		{"legacy project scalar trims", "", "", "jobdb: 'https://jobdb.example/config '\n", "config", true},
		{"legacy project command trims", "", "", "jobdb:\n  command: |\n    echo 'https://jobdb.example/config '\n", "config", true},
	} {
		testRun.Run(test.name, func(testRun *testing.T) {
			testRun.Setenv(JobDBEnv, test.env)
			if err := os.WriteFile(filepath.Join(configDir, "config.yaml"), []byte(test.config), 0o600); err != nil {
				testRun.Fatal(err)
			}
			legacy, err := ResolveJobDBTarget(testRun.Context(), root, test.explicit)
			if err != nil || legacy.TenantID != test.tenant {
				testRun.Fatalf("legacy target = %#v, %v; want %q", legacy, err, test.tenant)
			}
			exact, err := ResolveExactJobDBTarget(testRun.Context(), root, test.explicit)
			if test.rejectExact {
				if err == nil {
					testRun.Fatalf("exact resolver accepted lossy target: %#v", exact)
				}
			} else if err != nil || exact != legacy {
				testRun.Fatalf("exact target = %#v, %v; want %#v", exact, err, legacy)
			}
		})
	}
}
