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

// A batch may render HTML concurrently on a cold template cache.
var htmlTemplate = sync.OnceValues(webui.LoadTemplate)

func HTML(r *result.Result, writer io.Writer) error {
	tmpl, err := htmlTemplate()
	if err != nil {
		return err
	}
	parts := strings.Split(tmpl, constant.ReplacedStr)
	if len(parts) != 2 {
		return ErrTemplateInvalid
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
