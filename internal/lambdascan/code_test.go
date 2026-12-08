package lambdascan

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// `kcp update` (go-selfupdate) installs the first release asset ending in <os>_<arch>[ext];
// the Lambda zip must never match that pattern.
func TestReleaseAssetName_NotPickedByKcpUpdate(t *testing.T) {
	re := regexp.MustCompile(`(?i)(linux|darwin|windows)[_-](amd64|arm64)(\.zip|\.tar\.gz)?$`)
	assert.False(t, re.MatchString(ReleaseAssetName), ReleaseAssetName)
	assert.Equal(t, "kcp-lambda-scanner.zip", ReleaseAssetName)
	assert.Equal(t, "kcp_checksums.txt", ChecksumAssetName)
}

func releaseClient(zip []byte, sums string) (*Client, *fakeHTTP) {
	h := &fakeHTTP{bodies: map[string][]byte{
		DefaultReleaseBaseURL + "/v1.2.3/" + ChecksumAssetName: []byte(sums),
		DefaultReleaseBaseURL + "/v1.2.3/" + ReleaseAssetName:  zip,
	}}
	return &Client{HTTP: h}, h
}

func sha(b []byte) string {
	s := sha256.Sum256(b)
	return hex.EncodeToString(s[:])
}

func TestFetchCode_DownloadsAndVerifies(t *testing.T) {
	zip := []byte("zip-bytes")
	sums := sha([]byte("other")) + "  kcp_1.2.3_linux_arm64.tar.gz\n" + sha(zip) + "  " + ReleaseAssetName + "\n"
	c, h := releaseClient(zip, sums)
	for _, v := range []string{"1.2.3", "v1.2.3"} {
		got, err := c.FetchCode(context.Background(), CodeOptions{Version: v})
		require.NoError(t, err, v)
		assert.Equal(t, zip, got)
	}
	assert.Contains(t, h.urls, "https://github.com/confluentinc/kcp/releases/download/v1.2.3/kcp-lambda-scanner.zip")
}

func TestFetchCode_ChecksumMismatch(t *testing.T) {
	c, _ := releaseClient([]byte("tampered"), sha([]byte("original"))+"  "+ReleaseAssetName+"\n")
	_, err := c.FetchCode(context.Background(), CodeOptions{Version: "1.2.3"})
	require.ErrorContains(t, err, "checksum mismatch")
}

func TestFetchCode_AssetNotInChecksums(t *testing.T) {
	c, _ := releaseClient([]byte("zip"), sha([]byte("x"))+"  something-else.zip\n")
	_, err := c.FetchCode(context.Background(), CodeOptions{Version: "1.2.3"})
	require.ErrorContains(t, err, "not listed")
	require.ErrorContains(t, err, "--lambda-zip")
}

func TestFetchCode_MissingRelease(t *testing.T) {
	c := &Client{HTTP: &fakeHTTP{}}
	_, err := c.FetchCode(context.Background(), CodeOptions{Version: "1.2.3"})
	require.ErrorContains(t, err, "HTTP 404")
}

func TestFetchCode_DevBuildNeedsZip(t *testing.T) {
	c := &Client{HTTP: &fakeHTTP{}}
	for _, v := range []string{"", "dev", "1.2.3-localdev", "abc123"} {
		_, err := c.FetchCode(context.Background(), CodeOptions{Version: v})
		require.ErrorContains(t, err, "--lambda-zip", v)
	}
}

func TestFetchCode_LocalZip(t *testing.T) {
	p := filepath.Join(t.TempDir(), "scanner.zip")
	require.NoError(t, os.WriteFile(p, []byte("local"), 0o600))
	got, err := (&Client{}).FetchCode(context.Background(), CodeOptions{ZipPath: p, Version: "dev"})
	require.NoError(t, err)
	assert.Equal(t, []byte("local"), got)

	empty := filepath.Join(t.TempDir(), "empty.zip")
	require.NoError(t, os.WriteFile(empty, nil, 0o600))
	_, err = (&Client{}).FetchCode(context.Background(), CodeOptions{ZipPath: empty})
	require.ErrorContains(t, err, "empty")

	_, err = (&Client{}).FetchCode(context.Background(), CodeOptions{ZipPath: filepath.Join(t.TempDir(), "missing.zip")})
	require.Error(t, err)
}

func TestChecksumFor_BinaryMarker(t *testing.T) {
	got, err := checksumFor([]byte("ABCDEF *"+ReleaseAssetName+"\n"), ReleaseAssetName)
	require.NoError(t, err)
	assert.Equal(t, "abcdef", got)
}
