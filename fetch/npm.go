// This Source Code Form is subject to the terms of the Mozilla Public
// License, v. 2.0. If a copy of the MPL was not distributed with this
// file, You can obtain one at https://mozilla.org/MPL/2.0/.

package fetch

import (
	"context"
	"crypto/sha1"
	"crypto/sha512"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// NPMIntegrity fetches package metadata from registryURL (defaulting to
// https://registry.npmjs.org when empty), downloads the published tarball,
// and returns its SHA-512 Subresource Integrity digest ("sha512-<base64>").
func (c *Client) NPMIntegrity(ctx context.Context, registryURL, pkg, version string) (string, error) {
	registryURL = strings.TrimSpace(registryURL)
	if registryURL == "" {
		registryURL = "https://registry.npmjs.org"
	}
	registryURL = strings.TrimRight(registryURL, "/")

	registry, err := url.Parse(registryURL)
	if err != nil {
		return "", fmt.Errorf("fetch npm package %s@%s: parse registry URL: %w", pkg, version, err)
	}
	registryScheme := strings.ToLower(registry.Scheme)
	if (registryScheme != "http" && registryScheme != "https") || registry.Host == "" {
		return "", fmt.Errorf("fetch npm package %s@%s: invalid registry URL %q", pkg, version, registryURL)
	}

	var client *http.Client
	if c != nil {
		client = c.HTTP
	}
	if client == nil {
		client = http.DefaultClient
	}
	if registryScheme == "https" {
		secureClient := *client
		originalRedirect := client.CheckRedirect
		secureClient.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if strings.EqualFold(req.URL.Scheme, "http") {
				for _, previous := range via {
					if strings.EqualFold(previous.URL.Scheme, "https") {
						return errors.New("refusing HTTPS to HTTP redirect")
					}
				}
			}
			if originalRedirect != nil {
				return originalRedirect(req, via)
			}
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			return nil
		}
		client = &secureClient
	}

	metadataURL := registryURL + "/" + url.PathEscape(pkg) + "/" + url.PathEscape(version)
	metadataReq, err := http.NewRequestWithContext(ctx, http.MethodGet, metadataURL, nil)
	if err != nil {
		return "", fmt.Errorf("fetch npm package %s@%s: %w", pkg, version, err)
	}
	metadataReq.Header.Set("User-Agent", c.userAgent())
	metadataResp, err := client.Do(metadataReq)
	if err != nil {
		return "", fmt.Errorf("fetch npm package %s@%s: %w", pkg, version, err)
	}
	defer func() { _ = metadataResp.Body.Close() }()
	if registryScheme == "https" && metadataResp.Request != nil && strings.EqualFold(metadataResp.Request.URL.Scheme, "http") {
		return "", fmt.Errorf("fetch npm package %s@%s: registry redirected from HTTPS to HTTP", pkg, version)
	}
	if metadataResp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("fetch npm package %s@%s: unexpected status %s", pkg, version, metadataResp.Status)
	}

	var metadata struct {
		Dist struct {
			Integrity string `json:"integrity"`
			Tarball   string `json:"tarball"`
			Shasum    string `json:"shasum"`
		} `json:"dist"`
	}
	if err := json.NewDecoder(io.LimitReader(metadataResp.Body, 32<<20)).Decode(&metadata); err != nil {
		return "", fmt.Errorf("fetch npm package %s@%s: decode metadata: %w", pkg, version, err)
	}
	if metadata.Dist.Tarball == "" {
		return "", fmt.Errorf("fetch npm package %s@%s: dist.tarball is empty", pkg, version)
	}

	tarballURL, err := url.Parse(metadata.Dist.Tarball)
	if err != nil {
		return "", fmt.Errorf("fetch npm package %s@%s: parse dist.tarball: %w", pkg, version, err)
	}
	if tarballURL.Host == "" {
		return "", fmt.Errorf("fetch npm package %s@%s: dist.tarball is not absolute", pkg, version)
	}
	tarballScheme := strings.ToLower(tarballURL.Scheme)
	if tarballScheme != "http" && tarballScheme != "https" {
		return "", fmt.Errorf("fetch npm package %s@%s: dist.tarball has invalid scheme %q", pkg, version, tarballURL.Scheme)
	}
	if registryScheme == "https" && tarballScheme == "http" {
		return "", fmt.Errorf("fetch npm package %s@%s: refusing HTTPS registry HTTP tarball URL", pkg, version)
	}

	tarballReq, err := http.NewRequestWithContext(ctx, http.MethodGet, tarballURL.String(), nil)
	if err != nil {
		return "", fmt.Errorf("download npm tarball %s@%s: %w", pkg, version, err)
	}
	tarballReq.Header.Set("User-Agent", c.userAgent())
	tarballReq.Header.Set("Accept-Encoding", "identity")
	tarballResp, err := client.Do(tarballReq)
	if err != nil {
		return "", fmt.Errorf("download npm tarball %s@%s: %w", pkg, version, err)
	}
	defer func() { _ = tarballResp.Body.Close() }()
	if registryScheme == "https" && tarballResp.Request != nil && strings.EqualFold(tarballResp.Request.URL.Scheme, "http") {
		return "", fmt.Errorf("download npm tarball %s@%s: tarball redirected from HTTPS to HTTP", pkg, version)
	}
	if tarballResp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("download npm tarball %s@%s: unexpected status %s", pkg, version, tarballResp.Status)
	}

	sha512Hasher := sha512.New()
	var sha1Hasher = sha1.New()
	sha512Want := make([]string, 0, 1)
	for token := range strings.FieldsSeq(metadata.Dist.Integrity) {
		if strings.HasPrefix(token, "sha512-") {
			sha512Want = append(sha512Want, token)
		}
	}
	wantShasum := strings.TrimSpace(strings.ToLower(metadata.Dist.Shasum))
	useShasumFallback := len(sha512Want) == 0 && wantShasum != ""

	writer := io.Writer(sha512Hasher)
	if useShasumFallback {
		writer = io.MultiWriter(sha512Hasher, sha1Hasher)
	}
	if _, err := io.Copy(writer, tarballResp.Body); err != nil {
		return "", fmt.Errorf("download npm tarball %s@%s: %w", pkg, version, err)
	}
	computed := "sha512-" + base64.StdEncoding.EncodeToString(sha512Hasher.Sum(nil))

	if len(sha512Want) > 0 {
		if slices.Contains(sha512Want, computed) {
			return computed, nil
		}
		return "", fmt.Errorf("verify npm package %s@%s: integrity mismatch: %w: expected %s, got %s", pkg, version, ErrChecksumMismatch, strings.Join(sha512Want, " "), computed)
	}
	if useShasumFallback {
		gotShasum := hex.EncodeToString(sha1Hasher.Sum(nil))
		if gotShasum != wantShasum {
			return "", fmt.Errorf("verify npm package %s@%s: shasum mismatch: %w: expected %s, got %s", pkg, version, ErrChecksumMismatch, wantShasum, gotShasum)
		}
	}
	return computed, nil
}

// NPMIntegrityFunc returns an IntegrityFunc-style resolver backed by c.
func (c *Client) NPMIntegrityFunc(registryURL string) func(context.Context, string, string) (string, error) {
	return func(ctx context.Context, pkg, version string) (string, error) {
		return c.NPMIntegrity(ctx, registryURL, pkg, version)
	}
}
