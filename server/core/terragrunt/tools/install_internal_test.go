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
	"path/filepath"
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

func TestSignedInstallation(t *testing.T) {
	key, err := openpgp.NewEntity("Test", "", "signer@example.invalid", nil)
	Ok(t, err)
	var public, signature bytes.Buffer
	w, err := armor.Encode(&public, openpgp.PublicKeyType, nil)
	Ok(t, err)
	Ok(t, key.Serialize(w))
	Ok(t, w.Close())
	const data = "simulated release"
	asset := "terragrunt_" + runtime.GOOS + "_" + runtime.GOARCH
	if runtime.GOOS == "windows" {
		asset += ".exe"
	}
	sums := fmt.Sprintf("%x  %s\n", sha256.Sum256([]byte(data)), asset)
	Ok(t, openpgp.DetachSign(&signature, key, strings.NewReader(sums), nil))
	for _, tc := range []string{"concurrent", "wrong key", "forged checksum", "corrupt download", "interrupted"} {
		t.Run(tc, func(t *testing.T) {
			dir := t.TempDir()
			i := NewInstaller(dir, true)
			i.publicKey = public.String()
			if tc != "wrong key" {
				i.fingerprint = hex.EncodeToString(key.PrimaryKey.Fingerprint)
			}
			var downloads atomic.Int32
			i.client.Transport = roundTrip(func(req *http.Request) (*http.Response, error) {
				var body string
				base := releases + "/v1.2.4/"
				switch req.URL.String() {
				case base + "SHA256SUMS":
					body = sums
					if tc == "forged checksum" {
						body += "\n"
					}
				case base + "SHA256SUMS.gpgsig":
					body = signature.String()
				case base + asset:
					downloads.Add(1)
					if tc == "interrupted" {
						return nil, context.Canceled
					}
					body = data
					if tc == "corrupt download" {
						body += "bad"
					}
				default:
					return nil, fmt.Errorf("unexpected URL %s", req.URL)
				}
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
			})
			if tc != "concurrent" {
				_, err := i.Ensure(t.Context(), "1.2.4")
				Assert(t, err != nil, "accepted untrusted release")
				if tc == "wrong key" || tc == "forged checksum" {
					Equals(t, int32(0), downloads.Load())
				} else {
					Equals(t, int32(1), downloads.Load())
				}
				offline := NewInstaller(dir, false)
				_, err = offline.Ensure(t.Context(), "1.2.4")
				Assert(t, err != nil, "cached an incomplete release")
				return
			}
			var group sync.WaitGroup
			for range 10 {
				group.Go(func() {
					path, err := i.Ensure(t.Context(), "1.2.4")
					if err != nil || !filepath.IsAbs(path) {
						t.Errorf("install returned %q, %v", path, err)
					}
				})
			}
			group.Wait()
			Equals(t, int32(1), downloads.Load())
			offline := NewInstaller(dir, false)
			path, err := offline.Ensure(t.Context(), "1.2.4")
			Ok(t, err)
			got, err := os.ReadFile(path)
			Ok(t, err)
			Equals(t, data, string(got))
			Ok(t, os.WriteFile(path, []byte("corrupt"), 0o600))
			_, err = offline.Ensure(t.Context(), "1.2.4")
			Assert(t, err != nil, "accepted corrupt cached executable")
		})
	}
}

func TestPreinstalled(t *testing.T) {
	dir := t.TempDir()
	name := "terragrunt1.2.4"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(dir, name)
	data := []byte("simulated executable")
	Ok(t, os.WriteFile(path, data, 0o600))
	Ok(t, os.Chmod(path, 0o700))
	i := NewInstaller(dir, false)
	i.Digests = map[string]string{"1.2.4": fmt.Sprintf("%x", sha256.Sum256(data))}
	got, err := i.Ensure(t.Context(), "v1.2.4")
	Ok(t, err)
	Equals(t, path, got)
	for _, pin := range []string{"1.1.6", "../1.2.4", "1.2", "latest", "2.0.0", "1.2.4-rc1"} {
		_, err := i.Ensure(t.Context(), pin)
		Assert(t, err != nil, "accepted %q", pin)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = i.Ensure(ctx, "1.2.4")
	Equals(t, context.Canceled, err)
}
