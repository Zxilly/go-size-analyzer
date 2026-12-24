//go:build !embed && !js && !wasm

package webui

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/alecthomas/kong"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/constant"
)

const testHTML = "<html>" + constant.ReplacedStr + "</html>"

func templateServer(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for _, key := range []string{"LocalAppData", "HOME", "XDG_CACHE_HOME"} {
		t.Setenv(key, dir)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/slow":
			<-r.Context().Done()
		case "/invalid":
			_, _ = io.WriteString(w, "not a template")
		case "/error":
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		default:
			_, _ = io.WriteString(w, testHTML)
		}
	}))
	t.Cleanup(server.Close)
	url, client := downloadURL, templateClient
	t.Cleanup(func() { downloadURL, templateClient = url, client })
	downloadURL = server.URL
	return server.URL
}

func TestUpdateCacheFlag(t *testing.T) {
	templateServer(t)
	var option struct {
		Flag UpdateCacheFlag `help:"Update cache"`
	}

	exited := false

	k, err := kong.New(&option,
		kong.Name("test"),
		kong.Description("test"),
		kong.Exit(func(_ int) {
			exited = true
		}))
	require.NoError(t, err)

	_, err = k.Parse([]string{"--flag"})
	require.NoError(t, err)

	assert.True(t, exited)
}

func TestDownloadTimeout(t *testing.T) {
	url := templateServer(t)
	require.Positive(t, templateClient.Timeout)
	templateClient = &http.Client{Timeout: 100 * time.Millisecond}
	downloadURL = url + "/slow"
	_, err := download()
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestDownloadTemplateSizeLimit(t *testing.T) {
	templateServer(t)
	limit := maxTemplateSize
	t.Cleanup(func() { maxTemplateSize = limit })
	maxTemplateSize = int64(len(testHTML)) - 1
	got, err := LoadTemplate()
	require.ErrorContains(t, err, "exceeds")
	require.Empty(t, got)
	path, err := getCacheFilePath()
	require.NoError(t, err)
	require.NoFileExists(t, path)

	maxTemplateSize++
	got, err = LoadTemplate()
	require.NoError(t, err)
	require.Equal(t, testHTML, got)
}

func TestLoadTemplateIgnoresPreviousVersion(t *testing.T) {
	templateServer(t)
	path, err := getCacheFilePath()
	require.NoError(t, err)
	dir := filepath.Dir(path)
	old := filepath.Join(dir, "webui-v2.html")
	require.NoError(t, os.WriteFile(old, []byte("old"+testHTML), 0o600))

	got, err := LoadTemplate()
	require.NoError(t, err)
	require.Equal(t, testHTML, got)
	data, err := os.ReadFile(filepath.Join(dir, "webui-v3.html"))
	require.NoError(t, err)
	require.Equal(t, testHTML, string(data))
	require.Contains(t, BaseURL, "/ui-v3/")
}

func TestLoadTemplateRepairsCache(t *testing.T) {
	url := templateServer(t)
	path, err := getCacheFilePath()
	require.NoError(t, err)
	require.NoFileExists(t, path)
	require.Equal(t, testHTML, GetTemplate())
	for _, corrupt := range []string{"", "truncated", testHTML + testHTML} {
		require.NoError(t, os.WriteFile(path, []byte(corrupt), 0o600))
		got, err := LoadTemplate()
		require.NoError(t, err)
		require.Equal(t, testHTML, got)
	}
	downloadURL = url + "/error"
	require.Equal(t, testHTML, GetTemplate(), "valid cache must avoid downloads")
}

func TestUpdateCacheReplacesWholeFile(t *testing.T) {
	url := templateServer(t)
	dir := t.TempDir()
	path := filepath.Join(dir, "template.html")
	_, err := updateCache(path)
	require.NoError(t, err)
	// On Windows os.Stat may defer reading the file ID until SameFile,
	// by which time the path refers to the replacement. Snapshot the handle.
	original, err := os.Open(path)
	require.NoError(t, err)
	before, err := original.Stat()
	require.NoError(t, original.Close())
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, []byte("prior"), 0o600))
	for _, suffix := range []string{"/invalid", "/error"} {
		downloadURL = url + suffix
		_, err = updateCache(path)
		require.Error(t, err)
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, "prior", string(data))
	}
	downloadURL = url
	_, err = updateCache(path)
	require.NoError(t, err)
	after, err := os.Stat(path)
	require.NoError(t, err)
	require.False(t, os.SameFile(before, after), "replaced file must have a new identity")
	if runtime.GOOS != "windows" {
		require.Equal(t, os.FileMode(0o600), after.Mode().Perm())
	}
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, testHTML, string(data))
	blocked := filepath.Join(dir, "directory")
	require.NoError(t, os.Mkdir(blocked, 0o700))
	_, err = updateCache(blocked)
	require.Error(t, err)
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 2, "rename failure must remove the staged file")
}
