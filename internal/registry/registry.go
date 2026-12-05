// SPDX-FileCopyrightText: 2026 The spawnah authors
// SPDX-License-Identifier: Apache-2.0

// Package registry asks a container registry what an image name stands for
// now, without pulling the image, so that a plan can say a tag has moved.
// It speaks only as much of the registry protocol as that takes. Whatever it
// cannot do is an error the caller reports and carries on from: the check is
// a help, and `up` pulls with podman either way.
package registry

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"strings"
)

// maxManifest is far more than any manifest or index is.
const maxManifest = 4 << 20

// accept lists what a tag may stand for: an image for one platform, or an
// index of them.
var accept = []string{
	"application/vnd.oci.image.index.v1+json",
	"application/vnd.docker.distribution.manifest.list.v2+json",
	"application/vnd.oci.image.manifest.v1+json",
	"application/vnd.docker.distribution.manifest.v2+json",
}

var (
	digestRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	repoRe   = regexp.MustCompile(`^[a-z0-9][a-z0-9._/-]*$`)
	tagRe    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,127}$`)
)

// ref is an image name taken apart.
type ref struct {
	host string // where to ask
	name string // host as the name has it, for finding a login
	repo string
	tag  string // a tag, or a digest
}

// parse takes a name apart. Only names that say their registry are taken:
// which registry a short name means is podman's configuration to answer.
func parse(image string) (ref, error) {
	first, rest, ok := strings.Cut(image, "/")
	if !ok || (!strings.ContainsAny(first, ".:") && first != "localhost") {
		return ref{}, errors.New("the name does not say which registry it is in")
	}
	first = strings.ToLower(first)
	r := ref{host: first, name: first, tag: "latest"}
	if repo, digest, ok := strings.Cut(rest, "@"); ok {
		r.repo, r.tag = repo, digest
		// A tag before the digest is for people to read.
		r.repo, _, _ = strings.Cut(r.repo, ":")
	} else if repo, tag, ok := strings.Cut(rest, ":"); ok {
		r.repo, r.tag = repo, tag
	} else {
		r.repo = rest
	}
	// Both go into a URL as they are.
	if !repoRe.MatchString(r.repo) || strings.Contains(r.repo, "//") || strings.Contains(r.repo, "..") ||
		(!tagRe.MatchString(r.tag) && !digestRe.MatchString(r.tag)) {
		return ref{}, errors.New("not an image name")
	}
	if first == "docker.io" {
		r.host = "registry-1.docker.io"
		if !strings.Contains(r.repo, "/") {
			r.repo = "library/" + r.repo
		}
	}
	return r, nil
}

// Digest returns the digest of the image the name stands for on this
// machine's architecture: what podman reports for the image once pulled.
// authFile, if not empty, is a login file in podman's format.
func Digest(ctx context.Context, client *http.Client, image, authFile string) (string, error) {
	r, err := parse(image)
	if err != nil {
		return "", err
	}
	// A name with a digest in it is asked about like any other: the digest
	// may be an index's, and the platform's image under it is the answer.
	login, err := readLogin(authFile, r)
	if err != nil {
		return "", err
	}
	// A login must not leave by a door the registry opens for it: a redirect
	// to plain HTTP would carry it in the clear.
	safe := *client
	safe.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if req.URL.Scheme != "https" || len(via) >= 5 {
			return errors.New("the registry redirects somewhere spawnah will not follow")
		}
		return nil
	}
	body, served, err := fetch(ctx, &safe, r, login)
	if err != nil {
		return "", err
	}
	var m struct {
		SchemaVersion int `json:"schemaVersion"`
		Config        struct {
			Digest string `json:"digest"`
		} `json:"config"`
		Manifests []struct {
			Digest   string `json:"digest"`
			Platform struct {
				Architecture string `json:"architecture"`
				OS           string `json:"os"`
				Variant      string `json:"variant"`
			} `json:"platform"`
		} `json:"manifests"`
	}
	// What is taken for a digest decides whether a disk is rebuilt, so an
	// answer that is some other JSON, an error page for instance, is not
	// hashed as if it were an image.
	if err := json.Unmarshal(body, &m); err != nil || m.SchemaVersion != 2 {
		return "", errors.New("the registry's answer is not a manifest spawnah knows")
	}
	if len(m.Manifests) == 0 {
		if !digestRe.MatchString(m.Config.Digest) {
			return "", errors.New("the registry's answer is not a manifest spawnah knows")
		}
		sum := sha256.Sum256(body)
		digest := "sha256:" + hex.EncodeToString(sum[:])
		if served != "" && served != digest {
			return "", errors.New("the registry's answer does not match the digest it gives for it")
		}
		return digest, nil
	}
	// The variant podman would take on this architecture, or failing that
	// the first build for it.
	variant := map[string]string{"arm": "v7", "arm64": "v8"}[runtime.GOARCH]
	found := ""
	for _, e := range m.Manifests {
		if e.Platform.OS != "linux" || e.Platform.Architecture != runtime.GOARCH || !digestRe.MatchString(e.Digest) {
			continue
		}
		if e.Platform.Variant == variant || e.Platform.Variant == "" {
			return e.Digest, nil
		}
		if found == "" {
			found = e.Digest
		}
	}
	if found == "" {
		return "", fmt.Errorf("the image has no build for linux/%s", runtime.GOARCH)
	}
	return found, nil
}

// fetch gets the manifest, logging in the way the registry asks if it
// refuses the first try.
func fetch(ctx context.Context, client *http.Client, r ref, login string) (body []byte, digest string, err error) {
	manifest := "https://" + r.host + "/v2/" + r.repo + "/manifests/" + r.tag
	get := func(authorization string) (*http.Response, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, manifest, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", strings.Join(accept, ", "))
		if authorization != "" {
			req.Header.Set("Authorization", authorization)
		}
		return client.Do(req)
	}
	resp, err := get("")
	if err != nil {
		return nil, "", err
	}
	if resp.StatusCode == http.StatusUnauthorized {
		challenges := resp.Header.Values("WWW-Authenticate")
		_ = resp.Body.Close()
		authorization, err := answer(ctx, client, challenges, r, login)
		if err != nil {
			return nil, "", err
		}
		if resp, err = get(authorization); err != nil {
			return nil, "", err
		}
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, "", refused(login)
	case http.StatusNotFound:
		return nil, "", errors.New("the registry has no such image")
	default:
		return nil, "", fmt.Errorf("the registry answered with status %d", resp.StatusCode)
	}
	body, err = io.ReadAll(io.LimitReader(resp.Body, maxManifest+1))
	if err != nil {
		return nil, "", err
	}
	if len(body) > maxManifest {
		return nil, "", errors.New("the registry's answer is too large to be a manifest")
	}
	return body, resp.Header.Get("Docker-Content-Digest"), nil
}

func refused(login string) error {
	if login == "" {
		return errors.New("the registry wants a login and none was found for it in auth_file")
	}
	return errors.New("the registry refused the login")
}

var challengeRe = regexp.MustCompile(`(\w+)="([^"]*)"`)

// answer turns a registry's challenge into an Authorization header. login is
// "user:password" in base64, or empty.
func answer(ctx context.Context, client *http.Client, challenges []string, r ref, login string) (string, error) {
	// A registry may offer several ways in; a token is asked for where it
	// can be, since that works with no login too.
	params, basic := "", false
	for _, c := range challenges {
		scheme, rest, _ := strings.Cut(c, " ")
		switch strings.ToLower(scheme) {
		case "bearer":
			params = rest
		case "basic":
			basic = true
		}
	}
	switch {
	case params != "":
	case basic && login != "":
		return "Basic " + login, nil
	case basic:
		return "", refused(login)
	default:
		return "", errors.New("the registry asks for a kind of login spawnah does not know")
	}
	p := map[string]string{}
	for _, m := range challengeRe.FindAllStringSubmatch(params, -1) {
		p[m[1]] = m[2]
	}
	realm, err := url.Parse(p["realm"])
	if err != nil || realm.Scheme != "https" || realm.User != nil {
		return "", errors.New("the registry names no safe place to log in")
	}
	q := realm.Query()
	q.Set("service", p["service"])
	q.Set("scope", "repository:"+r.repo+":pull")
	realm.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), nil)
	if err != nil {
		return "", err
	}
	if login != "" {
		req.Header.Set("Authorization", "Basic "+login)
	}
	// The login goes to the place named and nowhere it points on to.
	direct := *client
	direct.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := direct.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", refused(login)
	}
	var token struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&token); err != nil {
		return "", err
	}
	if token.Token == "" {
		token.Token = token.AccessToken
	}
	if token.Token == "" {
		return "", errors.New("the registry gave no token")
	}
	return "Bearer " + token.Token, nil
}

// readLogin finds the image's login in a podman login file: the entry for
// the longest part of the image's name, as podman chooses.
func readLogin(authFile string, r ref) (string, error) {
	if authFile == "" {
		return "", nil
	}
	data, err := os.ReadFile(authFile) //nolint:gosec // the spec's own auth_file
	// A login file kept for root is not `plan`'s to read as someone else.
	// Without it a public image can still be looked up, and a private one
	// says a login is wanted.
	if errors.Is(err, os.ErrPermission) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	var file struct {
		Auths map[string]struct {
			Auth          string `json:"auth"`
			IdentityToken string `json:"identitytoken"`
		} `json:"auths"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		return "", fmt.Errorf("%s: %w", authFile, err)
	}
	keys := []string{}
	for key := r.name + "/" + r.repo; ; {
		keys = append(keys, key)
		i := strings.LastIndex(key, "/")
		if i < 0 {
			break
		}
		key = key[:i]
	}
	if r.name == "docker.io" {
		keys = append(keys, "https://index.docker.io/v1/")
	}
	for _, key := range keys {
		if entry, ok := file.Auths[key]; ok && entry.Auth != "" {
			if entry.IdentityToken != "" {
				return "", fmt.Errorf("%s: the login for %s is a kind spawnah cannot use", authFile, key)
			}
			if _, err := base64.StdEncoding.DecodeString(entry.Auth); err != nil {
				return "", fmt.Errorf("%s: the login for %s is not readable", authFile, key)
			}
			return entry.Auth, nil
		}
	}
	return "", nil
}
