// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const platformDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

// fakeRegistry serves one index at os:multi and one single image at
// private/os:one, the second only to a token got with the login user:pass.
func fakeRegistry(t *testing.T) (host string, client *http.Client, single string) {
	t.Helper()
	single = `{"schemaVersion":2,"config":{"digest":"sha256:` + strings.Repeat("c", 64) + `"},"layers":[]}`
	index := fmt.Sprintf(`{"schemaVersion":2,"manifests":[
		{"digest":"sha256:%064d","platform":{"architecture":"other","os":"linux"}},
		{"digest":%q,"platform":{"architecture":%q,"os":"linux"}}]}`, 2, platformDigest, runtime.GOARCH)
	var srv *httptest.Server
	srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v2/os/manifests/multi":
			fmt.Fprint(w, index)
		case "/v2/os/manifests/down":
			fmt.Fprint(w, `{"errors":[{"code":"MAINTENANCE"}]}`)
		case "/v2/os/manifests/hop":
			http.Redirect(w, r, "http://"+r.Host+"/v2/os/manifests/multi", http.StatusTemporaryRedirect)
		case "/token":
			want := "Basic " + base64.StdEncoding.EncodeToString([]byte("user:pass"))
			if r.Header.Get("Authorization") != want || r.URL.Query().Get("scope") != "repository:private/os:pull" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, `{"token":"t0ken"}`)
		case "/v2/private/os/manifests/one":
			if r.Header.Get("Authorization") != "Bearer t0ken" {
				w.Header().Set("WWW-Authenticate", `Bearer realm="`+srv.URL+`/token",service="test"`)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			fmt.Fprint(w, single)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)
	return strings.TrimPrefix(srv.URL, "https://"), srv.Client(), single
}

func TestDigest(t *testing.T) {
	host, client, single := fakeRegistry(t)
	ctx := context.Background()

	// An index gives this platform's image, as podman reports once pulled.
	got, err := Digest(ctx, client, host+"/os:multi", "")
	if err != nil || got != platformDigest {
		t.Errorf("index: %q, %v", got, err)
	}

	// One image's digest is the hash of what the registry served.
	auth := filepath.Join(t.TempDir(), "auth.json")
	login := base64.StdEncoding.EncodeToString([]byte("user:pass"))
	if err := os.WriteFile(auth, []byte(`{"auths":{"`+host+`":{"auth":"`+login+`"}}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(single))
	got, err = Digest(ctx, client, host+"/private/os:one", auth)
	if err != nil || got != "sha256:"+hex.EncodeToString(sum[:]) {
		t.Errorf("single image with a login: %q, %v", got, err)
	}

	for name, tc := range map[string]struct{ image, auth, want string }{
		"no login":       {host + "/private/os:one", "", "wants a login"},
		"not a manifest": {host + "/os:down", "", "not a manifest"},
		"to plain http":  {host + "/os:hop", "", "will not follow"},
		"odd tag":        {host + "/os:1?x=1", "", "not an image name"},
		"no such image":  {host + "/os:gone", "", "no such image"},
		"short name":     {"fedora:45", "", "does not say which registry"},
		"no auth file":   {host + "/os:multi", filepath.Join(t.TempDir(), "none"), "no such file"},
	} {
		if _, err := Digest(ctx, client, tc.image, tc.auth); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v; want containing %q", name, err, tc.want)
		}
	}
}

func TestParse(t *testing.T) {
	for image, want := range map[string]ref{
		"quay.io/fedora/fedora-bootc:45": {"quay.io", "quay.io", "fedora/fedora-bootc", "45"},
		"ghcr.io/a/b":                    {"ghcr.io", "ghcr.io", "a/b", "latest"},
		"docker.io/nginx":                {"registry-1.docker.io", "docker.io", "library/nginx", "latest"},
		"localhost:5000/os:1":            {"localhost:5000", "localhost:5000", "os", "1"},
		"Docker.io/a/b:1@sha256:" + strings.Repeat("a", 64): {"registry-1.docker.io", "docker.io", "a/b", "sha256:" + strings.Repeat("a", 64)},
	} {
		if got, err := parse(image); err != nil || got != want {
			t.Errorf("%s: %+v, %v", image, got, err)
		}
	}
}

func TestReadLogin(t *testing.T) {
	auth := filepath.Join(t.TempDir(), "auth.json")
	enc := func(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }
	content := `{"auths":{"ghcr.io":{"auth":"` + enc("wide:1") + `"},"ghcr.io/org":{"auth":"` + enc("narrow:2") + `"}}}`
	if err := os.WriteFile(auth, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	// The entry for the longest part of the name wins, as with podman.
	for repo, want := range map[string]string{"org/app": enc("narrow:2"), "other/app": enc("wide:1")} {
		got, err := readLogin(auth, ref{name: "ghcr.io", repo: repo})
		if err != nil || got != want {
			t.Errorf("%s: %q, %v", repo, got, err)
		}
	}
	if got, err := readLogin(auth, ref{name: "quay.io", repo: "a/b"}); err != nil || got != "" {
		t.Errorf("no entry: %q, %v", got, err)
	}
}
