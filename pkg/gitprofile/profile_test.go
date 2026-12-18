package gitprofile

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/colony-2/c2j/internal/celltest"
	"github.com/colony-2/jobdb/pkg/jobdb"
	"github.com/stretchr/testify/require"
)

func fixtureProfile() Profile {
	return Profile{Version: 1, Entries: []Entry{{URL: "https://git.example/team/", RewriteFrom: []string{"https://upstream.example/team/"}, Username: "bot", SecretRef: "ro-token"}, {URL: "https://git.example/team/special/", Username: "other", SecretRef: "other-token"}}}
}
func fixtureSnapshot() jobdb.ConfigurationSnapshot {
	raw, _ := json.Marshal(fixtureProfile())
	return jobdb.ConfigurationSnapshot{Values: map[string]json.RawMessage{ReadOnlyKey: json.RawMessage(`"work"`), ProfilePrefix + "work": raw}}
}
func TestProfileValidationAndMatching(t *testing.T) {
	p := fixtureProfile()
	require.NoError(t, p.Validate(false))
	for _, tc := range []struct{ protocol, host, path, user, want string }{
		{"https", "git.example", "team/repo.git", "", "ro-token"},
		{"https", "GIT.EXAMPLE:443", "team/special/repo.git", "other", "other-token"},
		{"http", "git.example", "team/repo.git", "", ""},
		{"http", "git.example:443", "team/repo.git", "", ""},
		{"https", "git.example:444", "team/repo.git", "", ""},
		{"https", "git.example.evil", "team/repo.git", "", ""},
		{"https", "git.example", "teammate/repo.git", "", ""},
		{"https", "git.example", "team/../outside", "", ""},
		{"https", "git.example", "team/%2e%2e/outside", "", ""},
		{"https", "git.example", "team/special/repo.git", "bot", ""},
	} {
		t.Run(tc.protocol+tc.host+tc.path+tc.user, func(t *testing.T) {
			entry, err := p.Match(tc.protocol, tc.host, tc.path, tc.user)
			if tc.want == "" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.want, entry.SecretRef)
			}
		})
	}
	for _, bad := range []string{
		`{"version":1,"entries":[{"url":"https://x/","username":"u","secret_ref":"x","typo":true}]}`,
		`{"version":1,"entries":[{"url":"https://user:password@x/"}]}`,
		`{"version":1,"entries":[{"url":"https://x/","rewrite_from":["https://x/a/"]}]}`,
		`{"version":1,"entries":[{"url":"https://x/"},{"url":"https://X:443/"}]}`,
		`{"version":1,"entries":[{"url":"https://x/","username":"u\npassword=oops","secret_ref":"x"}]}`,
		`{"version":1,"entries":[{"url":"http://user:password@x/"}]}`,
		`{"version":1,"entries":[{"url":"http://x/?token=private"}]}`,
		`{"version":1,"entries":[{"url":"http://x/#fragment"}]}`,
		`{"version":1,"entries":[{"url":"http://x/"},{"url":"http://X:80/"}]}`,
		`{"version":1,"entries":[{"url":"ssh://git@x/"}]}`,
	} {
		_, err := Decode([]byte(bad), false)
		require.Error(t, err)
	}
}

func TestHTTPProfileMatchingKeepsSchemesAndPortsSeparate(t *testing.T) {
	p := Profile{Version: 1, Entries: []Entry{
		{URL: "http://git.example/team/", Username: "git", SecretRef: "http-token"},
		{URL: "https://git.example:80/team/", Username: "git", SecretRef: "https-token"},
		{URL: "http://git.example:8080/team/", Username: "git", SecretRef: "test-token",
			RewriteFrom: []string{"https://github.com/", "http://github.com/", "git@github.com:"}},
	}}
	require.NoError(t, p.Validate(false))
	for _, tc := range []struct{ protocol, host, path, want string }{
		{"http", "git.example", "team/repo.git", "http-token"},
		{"http", "GIT.EXAMPLE:80", "team/repo.git", "http-token"},
		{"https", "git.example:80", "team/repo.git", "https-token"},
		{"http", "git.example:8080", "team/repo.git", "test-token"},
		{"https", "git.example:8080", "team/repo.git", ""},
		{"https", "git.example", "team/repo.git", ""},
		{"http", "git.example:443", "team/repo.git", ""},
		{"http", "git.example.evil", "team/repo.git", ""},
		{"http", "git.example", "teammate/repo.git", ""},
	} {
		t.Run(tc.protocol+tc.host+tc.path, func(t *testing.T) {
			entry, err := p.Match(tc.protocol, tc.host, tc.path, "")
			if tc.want == "" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.want, entry.SecretRef)
			}
		})
	}
}
func TestDefaultSelection(t *testing.T) {
	snapshot := fixtureSnapshot()
	name, err := (Selection{}).Resolve(snapshot)
	require.NoError(t, err)
	require.Equal(t, "work", name)
	name, err = (Selection{Publish: true}).Resolve(snapshot)
	require.NoError(t, err)
	require.Empty(t, name)
	name, err = (Selection{Explicit: true}).Resolve(snapshot)
	require.NoError(t, err)
	require.Empty(t, name)
	_, err = (Selection{Explicit: true, Value: "unknown"}).Resolve(snapshot)
	require.NoError(t, err)
	_, err = Load(snapshot, "unknown")
	require.Error(t, err)
}

func TestConventionalProfileDefaults(t *testing.T) {
	for _, publish := range []bool{false, true} {
		key, fallback := ReadOnlyKey, "read"
		if publish {
			key, fallback = ReadWriteKey, "write"
		}
		t.Run(fallback, func(t *testing.T) {
			profile, err := json.Marshal(fixtureProfile())
			require.NoError(t, err)
			for _, tc := range []struct {
				name      string
				selection Selection
				mapping   json.RawMessage
				want      string
			}{
				{name: "absent mapping", selection: Selection{Publish: publish}, want: fallback},
				{name: "configured mapping", selection: Selection{Publish: publish}, mapping: json.RawMessage(`"custom"`), want: "custom"},
				{name: "null mapping", selection: Selection{Publish: publish}, mapping: json.RawMessage(`null`)},
				{name: "explicit null", selection: Selection{Explicit: true, Publish: publish}},
				{name: "explicit name", selection: Selection{Explicit: true, Publish: publish, Value: "custom"}, want: "custom"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					snapshot := jobdb.ConfigurationSnapshot{Values: map[string]json.RawMessage{
						ProfilePrefix + fallback: profile,
						ProfilePrefix + "custom": profile,
					}}
					if tc.mapping != nil {
						snapshot.Values[key] = tc.mapping
					}
					name, err := tc.selection.Resolve(snapshot)
					require.NoError(t, err)
					require.Equal(t, tc.want, name)
					names, err := CredentialNames(tc.selection, snapshot)
					require.NoError(t, err)
					if tc.want == "" {
						require.Empty(t, names)
					} else {
						require.Equal(t, []string{"other-token", "ro-token"}, names)
					}
				})
			}
			selection := Selection{Publish: publish}
			name, err := selection.Resolve(jobdb.ConfigurationSnapshot{})
			require.NoError(t, err)
			require.Empty(t, name)
			// A present but invalid conventional profile must not be ignored.
			_, err = CredentialNames(selection, jobdb.ConfigurationSnapshot{Values: map[string]json.RawMessage{ProfilePrefix + fallback: json.RawMessage(`{}`)}})
			require.Error(t, err)
		})
	}
}

func TestScopeFreshnessClearAndIsolation(t *testing.T) {
	var calls atomic.Int32
	resolver := func(ctx context.Context, names []string) (jobdb.SecretResolveResult, error) {
		return jobdb.SecretResolveResult{Secrets: map[string]jobdb.SecretValue{names[0]: {Value: fmt.Sprintf("token-%d", calls.Add(1))}}}, nil
	}
	s, err := NewScope(celltest.Context(context.Background()), Selection{}, fixtureSnapshot(), resolver, "/usr/bin/c2j")
	require.NoError(t, err)
	defer s.Close()
	ctx := WithScope(celltest.Context(context.Background()), s)
	socket := filepath.Join(s.dir, "resolver.sock")
	req := Request{Operation: "credential", Protocol: "https", Host: "git.example", Path: "team/repo.git"}
	a, err := Call(ctx, socket, req)
	require.NoError(t, err)
	b, err := Call(ctx, socket, req)
	require.NoError(t, err)
	require.NotEqual(t, a.Secret.Value, b.Secret.Value)
	require.Error(t, s.CheckOutput(map[string]string{"leak": b.Secret.Value}))
	raw, err := json.Marshal(map[string]string{"leak": b.Secret.Value})
	require.NoError(t, err)
	require.Error(t, s.CheckOutput(raw), "serialized task data must not hide secrets as base64")
	_, err = Call(ctx, socket, Request{Operation: "secret", Name: "rw-token"})
	require.Error(t, err)
	require.EqualValues(t, 2, calls.Load())
	_, err = Call(ctx, socket, Request{Operation: "activate", Name: "rw"})
	require.Error(t, err)
	_, err = Call(ctx, socket, Request{Operation: "clear"})
	require.NoError(t, err)
	_, err = Call(ctx, socket, Request{Operation: "clear"})
	require.NoError(t, err)
	_, err = Call(ctx, socket, req)
	require.Error(t, err)
	active, err := os.ReadFile(filepath.Join(s.dir, "active.gitconfig"))
	require.NoError(t, err)
	require.NotContains(t, string(active), "rewrites.gitconfig")
	_, err = Call(ctx, socket, Request{Operation: "activate", Name: "work"})
	require.NoError(t, err)
	_, err = Call(ctx, socket, req)
	require.NoError(t, err)
	env := Env(ctx, []string{"GIT_CONFIG_COUNT=9", "GIT_CONFIG_VALUE_8=bad", "GIT_TRACE=1", "GIT_ASKPASS=bad", "UNRELATED=keep"})
	require.NotContains(t, strings.Join(env, "\n"), "bad")
	require.Contains(t, env, "UNRELATED=keep")
	s.Close()
	_, err = Call(ctx, socket, req)
	require.Error(t, err)
	_, err = os.Stat(s.dir)
	require.True(t, os.IsNotExist(err))
}

func TestWorkspaceCacheCredentialRenewal(t *testing.T) {
	const route = "https://git.example/team/repo.git"
	var current atomic.Value
	resolve := func(_ context.Context, names []string) (jobdb.SecretResolveResult, error) {
		return jobdb.SecretResolveResult{Secrets: map[string]jobdb.SecretValue{
			names[0]: current.Load().(jobdb.SecretValue),
		}}, nil
	}
	s, err := NewScope(t.Context(), Selection{}, fixtureSnapshot(), resolve, "")
	require.NoError(t, err)
	defer s.Close()
	ctx := s.Context()
	socket := filepath.Join(s.dir, "resolver.sock")
	req := Request{Operation: "credential", Protocol: "https", Host: "git.example", Path: "team/repo.git"}
	_, ok := WorkspaceCacheAdmission(ctx, route, false)
	require.False(t, ok, "a matching profile alone must not admit a cache entry")
	initial := jobdb.SecretValue{ProviderID: "issuer", Value: "first-token", Version: "v1"}
	current.Store(initial)
	_, err = Call(ctx, socket, req)
	require.NoError(t, err)
	key, ok := WorkspaceCacheAdmission(ctx, route, false)
	require.True(t, ok)
	unbind, ok := BindWorkspaceCacheAuth(ctx, route, false, key)
	require.True(t, ok)
	for _, renewed := range []jobdb.SecretValue{
		{ProviderID: "issuer", Value: "first-token", Version: "v2"},
		{ProviderID: "issuer", Value: "second-token", Version: "v1"},
	} {
		current.Store(renewed)
		res, err := Call(ctx, socket, req)
		require.NoError(t, err)
		require.Equal(t, renewed.Value, res.Secret.Value)
		require.Equal(t, renewed.Version, res.Secret.Version)
		after, ok := WorkspaceCacheAdmission(ctx, route, false)
		require.True(t, ok)
		require.Equal(t, key, after)
	}
	otherRoute := req
	otherRoute.Path = "team/special/repo.git"
	_, err = Call(ctx, socket, otherRoute)
	require.ErrorContains(t, err, "Git authorization changed")
	expired := time.Now().Add(-time.Minute)
	current.Store(jobdb.SecretValue{ProviderID: "issuer", Value: "expired-token", ExpiresAt: &expired})
	_, err = Call(ctx, socket, req)
	require.ErrorContains(t, err, "secret resolution unavailable")
	initial.ProviderID = "other-issuer"
	current.Store(initial)
	_, err = Call(ctx, socket, req)
	require.ErrorContains(t, err, "Git authorization changed")
	unbind()
	_, err = Call(ctx, socket, req)
	require.NoError(t, err)
	other, ok := WorkspaceCacheAdmission(ctx, route, false)
	require.True(t, ok)
	require.NotEqual(t, key, other)
	_, ok = BindWorkspaceCacheAuth(ctx, route, false, key)
	require.False(t, ok)
}

func TestRedactionSurvivesCancellationUntilTaskReturns(t *testing.T) {
	ctx, cancel := context.WithCancel(celltest.Context(context.Background()))
	defer cancel()
	s, err := NewScope(ctx, Selection{}, fixtureSnapshot(), nil, "/usr/bin/c2j")
	require.NoError(t, err)
	release := s.RetainRedaction()
	defer release()
	require.NoError(t, s.redactor.Register("cancelled-task-secret"))
	cancel()
	s.Close()
	require.Error(t, s.CheckOutput([]byte(`{"leak":"cancelled-task-secret"}`)))
	require.NotContains(t, s.Error(fmt.Errorf("cancelled-task-secret")).Error(), "cancelled-task-secret")
}
func TestClearSuppressesInFlightReply(t *testing.T) {
	entered, release := make(chan struct{}), make(chan struct{})
	s, err := NewScope(celltest.Context(context.Background()), Selection{}, fixtureSnapshot(), func(ctx context.Context, n []string) (jobdb.SecretResolveResult, error) {
		close(entered)
		<-release
		return jobdb.SecretResolveResult{Secrets: map[string]jobdb.SecretValue{n[0]: {Value: "late-secret"}}}, nil
	}, "/usr/bin/c2j")
	require.NoError(t, err)
	defer s.Close()
	socket := filepath.Join(s.dir, "resolver.sock")
	done := make(chan error, 1)
	go func() {
		_, err := Call(celltest.Context(context.Background()), socket, Request{Operation: "secret", Name: "ro-token"})
		done <- err
	}()
	select {
	case <-entered:
	case <-time.After(time.Second):
		t.Fatal("resolver not entered")
	}
	_, err = Call(celltest.Context(context.Background()), socket, Request{Operation: "clear"})
	require.NoError(t, err)
	close(release)
	select {
	case err := <-done:
		require.Error(t, err)
	case <-time.After(time.Second):
		t.Fatal("resolution stuck")
	}
}
