// Copyright 2026 The Atlantis Authors
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/ProtonMail/go-crypto/openpgp"
	"github.com/gofrs/flock"
)

const (
	releases = "https://github.com/gruntwork-io/terragrunt/releases/download"
	// https://docs.terragrunt.com/getting-started/install/
	signingKey = "68c80f86df98e710c0f22e2e577774aca847cc49"
)

// Gruntwork's public release key from https://gruntwork.io/.well-known/pgp-key.txt.
// Ship it alongside the pinned fingerprint so mirrors need only serve releases.
//
//go:embed gruntwork.asc
var releaseKey string

// Installer trusts only operator settings and the server-owned bin directory.
// Set Mirror and Digests once, before concurrent use.
type Installer struct {
	Mirror  string
	Digests map[string]string // Optional allowlist of version to SHA-256 for this platform.

	binDir        string
	allowDownload bool
	client        *http.Client
	fingerprint   string
	publicKey     string
}

func NewInstaller(binDir string, allowDownload bool) *Installer {
	return &Installer{
		binDir: binDir, allowDownload: allowDownload,
		Mirror: releases, fingerprint: signingKey, publicKey: releaseKey,
		client: &http.Client{Timeout: 3 * time.Minute, CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if req.URL.Scheme != "https" || len(via) >= 10 {
				return errors.New("unsafe Terragrunt download redirect")
			}
			return nil
		}},
	}
}

// Ensure returns a verified executable without invoking any tool. Preinstall
// terragruntX.Y.Z in binDir with its operator digest for offline use.
func (i *Installer) Ensure(ctx context.Context, version string) (string, error) {
	v, err := exact(version, true)
	if err != nil {
		return "", err
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if !filepath.IsAbs(i.binDir) {
		return "", fmt.Errorf("expected an absolute tool directory, got %q", i.binDir)
	}
	digest, pinned := i.Digests[v]
	if i.Digests != nil && !pinned {
		return "", fmt.Errorf("server has not approved Terragrunt %s", v)
	}
	platform := runtime.GOOS + "_" + runtime.GOARCH
	asset := "terragrunt_" + platform
	name := "terragrunt" + v
	if runtime.GOOS == "windows" {
		asset += ".exe"
		name += ".exe"
	}
	if pinned {
		if !validDigest(digest) {
			return "", fmt.Errorf("invalid operator SHA-256 for Terragrunt %s", v)
		}
		path := filepath.Join(i.binDir, name)
		if err := verifyFile(path, digest); !errors.Is(err, fs.ErrNotExist) {
			if err != nil {
				return "", err
			}
			return path, nil
		}
	}

	dir := filepath.Join(i.binDir, "terragrunt", platform)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	path := filepath.Join(dir, name)
	lock := flock.New(path + ".lock")
	locked, err := lock.TryLockContext(ctx, 25*time.Millisecond)
	if err != nil {
		return "", fmt.Errorf("locking %s: %w", path, err)
	}
	if !locked {
		return "", fmt.Errorf("could not lock %s", path)
	}
	defer lock.Unlock() //nolint:errcheck

	// The receipt is written only after verifying the signed release list.
	// Keep it in the server-owned cache so hits need no network access.
	cache, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer cache.Close()
	receipt := name + ".sha256"
	if !pinned {
		raw, err := cache.ReadFile(receipt)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		digest = string(raw)
	}
	if err := verifyFile(path, digest); !errors.Is(err, fs.ErrNotExist) {
		if err != nil {
			return "", err
		}
		return path, nil
	}
	if !i.allowDownload {
		return "", fmt.Errorf("cannot install Terragrunt %s because downloads are disabled", v)
	}
	base := strings.TrimRight(i.Mirror, "/") + "/v" + v + "/"
	if !pinned {
		digest, err = i.releaseDigest(ctx, base, asset)
		if err != nil {
			return "", err
		}
	}
	tmp, err := os.CreateTemp(dir, ".terragrunt-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name()) //nolint:errcheck
	hash := sha256.New()
	err = i.download(ctx, base+asset, io.MultiWriter(tmp, hash), 512<<20)
	closeErr := tmp.Close()
	if err != nil {
		return "", err
	}
	if closeErr != nil {
		return "", closeErr
	}
	if !strings.EqualFold(hex.EncodeToString(hash.Sum(nil)), digest) {
		return "", fmt.Errorf("SHA-256 mismatch for Terragrunt %s", v)
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if err := os.Chmod(tmp.Name(), 0o700); err != nil {
		return "", err
	}
	if !pinned {
		if err := cache.WriteFile(receipt, []byte(digest), 0o600); err != nil {
			return "", err
		}
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return "", err
	}
	return path, nil
}

func verifyFile(path, digest string) error {
	info, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !validDigest(digest) || !info.Mode().IsRegular() || (runtime.GOOS != "windows" && info.Mode()&0o111 == 0) {
		return fmt.Errorf("expected a regular executable with a trusted SHA-256 at %q", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	hash := sha256.New()
	if _, err := io.Copy(hash, f); err != nil {
		return err
	}
	if !strings.EqualFold(hex.EncodeToString(hash.Sum(nil)), digest) {
		return fmt.Errorf("SHA-256 mismatch for %q", path)
	}
	return nil
}

func validDigest(digest string) bool {
	_, err := hex.DecodeString(digest)
	return len(digest) == 2*sha256.Size && err == nil
}

// ValidateDefaults checks server settings without fetching a release.
func ValidateDefaults(version, mirror string) error {
	if version != "" {
		if _, err := exact(version, true); err != nil {
			return errors.New("terragrunt-version requires a stable 1.x release in X.Y.Z format")
		}
	}
	if mirror != "" {
		u, err := url.Parse(mirror)
		if err != nil || !validReleaseURL(u) {
			return errors.New("terragrunt-mirror requires an HTTPS URL without credentials, query or fragment")
		}
	}
	return nil
}

func validReleaseURL(u *url.URL) bool {
	return u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.RawQuery == "" && !u.ForceQuery && u.Fragment == ""
}

func (i *Installer) download(ctx context.Context, url string, dst io.Writer, limit int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	if !validReleaseURL(req.URL) {
		return fmt.Errorf("expected a trusted HTTPS release URL")
	}
	response, err := i.client.Do(req)
	if err != nil {
		return fmt.Errorf("downloading %s: %w", url, err)
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("downloading %s: HTTP %d", url, response.StatusCode)
	}
	n, err := io.Copy(dst, io.LimitReader(response.Body, limit+1))
	if err != nil {
		return fmt.Errorf("downloading %s: %w", url, err)
	}
	if n == 0 || n > limit {
		return fmt.Errorf("invalid release asset size for %s", url)
	}
	return nil
}

func (i *Installer) releaseDigest(ctx context.Context, base, asset string) (string, error) {
	var sums, signature bytes.Buffer
	keys, err := openpgp.ReadArmoredKeyRing(strings.NewReader(i.publicKey))
	if err != nil {
		return "", fmt.Errorf("reading Gruntwork signing key: %w", err)
	}
	if len(keys) != 1 || hex.EncodeToString(keys[0].PrimaryKey.Fingerprint) != i.fingerprint {
		return "", errors.New("unexpected Gruntwork signing key fingerprint")
	}
	if err := i.download(ctx, base+"SHA256SUMS", &sums, 1<<20); err != nil {
		return "", err
	}
	if err := i.download(ctx, base+"SHA256SUMS.gpgsig", &signature, 1<<20); err != nil {
		return "", err
	}
	if _, err := openpgp.CheckDetachedSignature(keys, bytes.NewReader(sums.Bytes()), &signature, nil); err != nil {
		return "", fmt.Errorf("verifying Terragrunt release signature: %w", err)
	}
	for line := range strings.SplitSeq(sums.String(), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == asset && validDigest(fields[0]) {
			return fields[0], nil
		}
	}
	return "", fmt.Errorf("missing signed checksum for %q", asset)
}
