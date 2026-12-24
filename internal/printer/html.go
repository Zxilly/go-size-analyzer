//go:build !js && !wasm

package printer

import (
	"errors"
	"io"
	"strings"
	"sync"

	"github.com/Zxilly/go-size-analyzer/internal/constant"
	"github.com/Zxilly/go-size-analyzer/internal/result"
	"github.com/Zxilly/go-size-analyzer/internal/webui"
)

var ErrTemplateInvalid = errors.New("template invalid")

var (
	loadHTMLTemplate = webui.LoadTemplate
	htmlTemplateMu   sync.Mutex
	htmlParts        []string
)

// Serialize cold loads across batch workers. Only keep a usable template so
// a subsequent render can retry after a transient failure.
func htmlTemplate() ([]string, error) {
	htmlTemplateMu.Lock()
	defer htmlTemplateMu.Unlock()
	if htmlParts != nil {
		return htmlParts, nil
	}
	tmpl, err := loadHTMLTemplate()
	if err != nil {
		return nil, err
	}
	parts := strings.SplitN(tmpl, constant.ReplacedStr, 3)
	if len(parts) != 2 {
		return nil, ErrTemplateInvalid
	}
	htmlParts = parts
	return htmlParts, nil
}

func HTML(r *result.Result, writer io.Writer) error {
	parts, err := htmlTemplate()
	if err != nil {
		return err
	}

	_, err = writer.Write([]byte(parts[0]))
	if err != nil {
		return err
	}

	err = JSON(r, writer, &JSONOption{FileDetail: true, EscapeForHTML: true})
	if err != nil {
		return err
	}

	_, err = writer.Write([]byte(parts[1]))
	return err
}
