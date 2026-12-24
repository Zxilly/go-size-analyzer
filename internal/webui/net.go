//go:build !embed

package webui

import (
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/alecthomas/kong"

	gsa "github.com/Zxilly/go-size-analyzer"
	"github.com/Zxilly/go-size-analyzer/internal/constant"
	"github.com/Zxilly/go-size-analyzer/internal/utils"
)

const BaseURL = "https://github.com/Zxilly/go-size-analyzer/releases/download/ui-v" +
	gsa.StaticVersion +
	"/index.html"

var (
	maxTemplateSize int64 = 32 << 20
	downloadURL           = BaseURL
	templateClient        = &http.Client{Timeout: 30 * time.Second}
)

func GetTemplate() string {
	tmpl, err := LoadTemplate()
	if err != nil {
		utils.FatalError(err)
	}
	return tmpl
}

func (UpdateCacheFlag) BeforeReset(app *kong.Kong, _ kong.Vars) error {
	p, err := getCacheFilePath()
	if err != nil {
		return err
	}

	_, err = updateCache(p)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(app.Stderr, "Cache updated: %s\n", p)
	if err != nil {
		return err
	}
	app.Exit(0)
	return nil
}

func download() (string, error) {
	slog.Info("Downloading template")
	resp, err := templateClient.Get(downloadURL)
	if err != nil {
		return "", err
	}
	defer func() {
		_ = resp.Body.Close()
	}()

	// check status code
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("failed to download template: %s", resp.Status)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTemplateSize+1))
	if err != nil {
		return "", err
	}

	if int64(len(body)) > maxTemplateSize {
		return "", fmt.Errorf("downloaded template exceeds %d bytes", maxTemplateSize)
	}

	tmpl := string(body)
	if strings.Count(tmpl, constant.ReplacedStr) != 1 {
		return "", fmt.Errorf("invalid template downloaded from %s", downloadURL)
	}
	return tmpl, nil
}

func getCacheFilePath() (string, error) {
	dir, err := os.UserCacheDir()
	if err != nil {
		return "", err
	}

	cacheDir := filepath.Join(dir, "go-size-analyzer")

	err = os.MkdirAll(cacheDir, 0o755)
	if err != nil {
		return "", err
	}

	file := filepath.Join(cacheDir, fmt.Sprintf("webui-v%s.html", gsa.StaticVersion))

	return file, nil
}

func LoadTemplate() (string, error) {
	cacheFile, err := getCacheFilePath()
	if err != nil {
		return "", err
	}

	data, err := os.ReadFile(cacheFile)
	if err == nil {
		if tmpl := string(data); strings.Count(tmpl, constant.ReplacedStr) == 1 {
			return tmpl, nil
		}
	} else if !os.IsNotExist(err) {
		slog.Error(fmt.Sprintf("failed to read cache file: %v", err))
		return download()
	}
	return updateCache(cacheFile)
}

func updateCache(cacheFilePath string) (string, error) {
	tmpl, err := download()
	if err != nil {
		return "", err
	}

	tmp, err := os.CreateTemp(filepath.Dir(cacheFilePath), ".webui-*")
	if err != nil {
		return "", err
	}
	path := tmp.Name()
	defer func() { _ = os.Remove(path) }()
	if _, err := tmp.WriteString(tmpl); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	if err := os.Rename(path, cacheFilePath); err != nil {
		return "", err
	}
	return tmpl, nil
}
