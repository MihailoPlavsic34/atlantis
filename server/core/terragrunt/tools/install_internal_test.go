// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/ProtonMail/go-crypto/openpgp/armor"
	. "github.com/runatlantis/atlantis/testing"
)

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestReleaseMirrorNeedsNoExternalKeyHost(t *testing.T) {
	i := NewInstaller(t.TempDir(), true)
	const mirror = "https://mirror.invalid/v1.2.4/"
	stop := false
	i.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
		if req.URL.String() != mirror+"SHA256SUMS" {
			return nil, fmt.Errorf("unreachable outside the mirror: %s", req.URL)
		}
		stop = true
		return nil, context.Canceled
	})
	_, err := i.releaseDigest(t.Context(), mirror, "terragrunt_linux_amd64")
	Assert(t, stop && err != nil, "expected the pinned key to load before requesting mirrored checksums, got %v", err)
}

const (
	testRelease = "simulated release"
	testAsset   = "terragrunt_" + runtime.GOOS + "_" + runtime.GOARCH
)

// signedRelease serves Terragrunt 1.2.4 signed by a throwaway key. Tests change
// a field to break one part of it.
type signedRelease struct {
	sums, signature, binary string
	downloadErr             error
	downloads               atomic.Int32
	installer               *Installer
}

func newSignedRelease(t *testing.T) *signedRelease {
	if runtime.GOOS == "windows" {
		t.Skip("the fixture serves Unix asset names")
	}
	key, err := openpgp.NewEntity("Test", "", "signer@example.invalid", nil)
	Ok(t, err)
	var public, signature bytes.Buffer
	w, err := armor.Encode(&public, openpgp.PublicKeyType, nil)
	Ok(t, err)
	Ok(t, key.Serialize(w))
	Ok(t, w.Close())
	sums := fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte(testRelease)), testAsset)
	Ok(t, openpgp.DetachSign(&signature, key, strings.NewReader(sums), nil))

	r := &signedRelease{sums: sums, signature: signature.String(), binary: testRelease, installer: NewInstaller(t.TempDir(), true)}
	r.installer.publicKey = public.String()
	r.installer.fingerprint = hex.EncodeToString(key.PrimaryKey.Fingerprint)
	r.installer.client.Transport = roundTrip(r.serve)
	return r
}

func (r *signedRelease) serve(req *http.Request) (*http.Response, error) {
	var body string
	switch strings.TrimPrefix(req.URL.String(), releases+"/v1.2.4/") {
	case "SHA256SUMS":
		body = r.sums
	case "SHA256SUMS.gpgsig":
		body = r.signature
	case testAsset:
		r.downloads.Add(1)
		if r.downloadErr != nil {
			return nil, r.downloadErr
		}
		body = r.binary
	default:
		return nil, fmt.Errorf("unexpected URL %s", req.URL)
	}
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
}

// cached looks up the release with downloads disabled.
func (r *signedRelease) cached(t *testing.T) (string, error) {
	return NewInstaller(r.installer.binDir, false).Ensure(t.Context(), "1.2.4")
}

func TestInstallRejectsUntrustedReleases(t *testing.T) {
	for name, tc := range map[string]struct {
		tamper        func(*signedRelease)
		wantDownloads int32
	}{
		"wrong key":            {func(r *signedRelease) { r.installer.fingerprint = signingKey }, 0},
		"forged checksum":      {func(r *signedRelease) { r.sums += "\n" }, 0},
		"corrupt download":     {func(r *signedRelease) { r.binary += "bad" }, 1},
		"interrupted download": {func(r *signedRelease) { r.downloadErr = context.Canceled }, 1},
	} {
		t.Run(name, func(t *testing.T) {
			r := newSignedRelease(t)
			tc.tamper(r)
			_, err := r.installer.Ensure(t.Context(), "1.2.4")
			Assert(t, err != nil, "accepted an untrusted release")
			Equals(t, tc.wantDownloads, r.downloads.Load())
			_, err = r.cached(t)
			Assert(t, err != nil, "cached an untrusted release")
		})
	}
}

func TestInstallCachesOneDownload(t *testing.T) {
	r := newSignedRelease(t)
	var group sync.WaitGroup
	for range 10 {
		group.Go(func() {
			if _, err := r.installer.Ensure(t.Context(), "1.2.4"); err != nil {
				t.Error(err)
			}
		})
	}
	group.Wait()
	Equals(t, int32(1), r.downloads.Load())
	path, err := r.cached(t)
	Ok(t, err)
	got, err := os.ReadFile(path)
	Ok(t, err)
	Equals(t, testRelease, string(got))
}

func TestInstallRejectsCorruptCache(t *testing.T) {
	r := newSignedRelease(t)
	path, err := r.installer.Ensure(t.Context(), "1.2.4")
	Ok(t, err)
	Ok(t, os.WriteFile(path, []byte("corrupt"), 0o600))
	_, err = r.cached(t)
	ErrContains(t, "SHA-256 mismatch", err)
}

func TestInstallNeedsAnExactVersion(t *testing.T) {
	i := NewInstaller(t.TempDir(), false)
	for _, pin := range []string{"../1.2.4", "1.2", "latest", "2.0.0", "1.2.4-rc1"} {
		_, err := i.Ensure(t.Context(), pin)
		Assert(t, err != nil && !strings.Contains(err.Error(), "downloads are disabled"), "accepted %q, got %v", pin, err)
	}
}
