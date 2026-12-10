package lambdascan

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"strings"
)

const (
	// ReleaseAssetName is the Lambda zip (bootstrap + linux/arm64 kcp) attached to each kcp
	// release. It deliberately does not end in <os>_<arch>: `kcp update` (go-selfupdate) picks the
	// first asset with that suffix as the kcp binary for the platform.
	ReleaseAssetName = "kcp-lambda-scanner.zip"

	// ChecksumAssetName is the release's sha256sum file ("<hex>  <name>" per line).
	ChecksumAssetName = "kcp_checksums.txt"

	// DefaultReleaseBaseURL serves release assets as <base>/<tag>/<asset>.
	DefaultReleaseBaseURL = "https://github.com/confluentinc/kcp/releases/download"

	maxAssetBytes = 256 << 20
)

var releaseVersionRE = regexp.MustCompile(`^v?\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?$`)

// CodeOptions selects the function code.
type CodeOptions struct {
	// ZipPath reads the zip from a local file instead of downloading it (dev builds).
	ZipPath string
	// Version is the running kcp version; the release with this tag is downloaded.
	Version string
}

// FetchCode returns the function zip: the local ZipPath if set, otherwise the release asset for
// Version, verified against the release's SHA-256 checksums file. The Lambda's kcp must match the
// local one so it reads and writes the same state schema; dev builds have no release and need ZipPath.
func (c *Client) FetchCode(ctx context.Context, opts CodeOptions) ([]byte, error) {
	if opts.ZipPath != "" {
		b, err := os.ReadFile(opts.ZipPath)
		if err != nil {
			return nil, fmt.Errorf("failed to read Lambda zip: %w", err)
		}
		if len(b) == 0 {
			return nil, fmt.Errorf("lambda zip %s is empty", opts.ZipPath)
		}
		return b, nil
	}
	if !releaseVersionRE.MatchString(opts.Version) || strings.HasSuffix(opts.Version, "-localdev") {
		return nil, fmt.Errorf("kcp version %q is a development build with no matching release; pass --lambda-zip with a zip built by `make build-lambda-scanner`", opts.Version)
	}
	tag := "v" + strings.TrimPrefix(opts.Version, "v")

	sums, err := c.download(ctx, tag, ChecksumAssetName)
	if err != nil {
		return nil, err
	}
	want, err := checksumFor(sums, ReleaseAssetName)
	if err != nil {
		return nil, fmt.Errorf("release %s: %w; pass --lambda-zip with a zip built by `make build-lambda-scanner`", tag, err)
	}
	zip, err := c.download(ctx, tag, ReleaseAssetName)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256(zip)
	if got := hex.EncodeToString(sum[:]); got != want {
		return nil, fmt.Errorf("release %s: %s checksum mismatch (got %s, want %s)", tag, ReleaseAssetName, got, want)
	}
	return zip, nil
}

func (c *Client) download(ctx context.Context, tag, asset string) ([]byte, error) {
	base := c.ReleaseBaseURL
	if base == "" {
		base = DefaultReleaseBaseURL
	}
	url := strings.TrimRight(base, "/") + "/" + tag + "/" + asset
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	doer := c.HTTP
	if doer == nil {
		doer = http.DefaultClient
	}
	resp, err := doer.Do(req)
	if err != nil {
		return nil, fmt.Errorf("failed to download %s: %w", url, err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to download %s: HTTP %d", url, resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxAssetBytes+1))
	if err != nil {
		return nil, fmt.Errorf("failed to download %s: %w", url, err)
	}
	if len(b) > maxAssetBytes {
		return nil, fmt.Errorf("failed to download %s: larger than %d bytes", url, maxAssetBytes)
	}
	return b, nil
}

// checksumFor returns the hex SHA-256 for name from a sha256sum-format file.
func checksumFor(sums []byte, name string) (string, error) {
	sc := bufio.NewScanner(bytes.NewReader(sums))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) != 2 {
			continue
		}
		if strings.TrimPrefix(fields[1], "*") == name {
			return strings.ToLower(fields[0]), nil
		}
	}
	return "", fmt.Errorf("%s not listed in %s", name, ChecksumAssetName)
}
