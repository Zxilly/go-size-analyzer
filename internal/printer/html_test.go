//go:build !js && !wasm

package printer

import (
	"bytes"
	"errors"
	"io"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/Zxilly/go-size-analyzer/internal/constant"
	"github.com/Zxilly/go-size-analyzer/internal/result"
)

func TestHTMLRetriesFailedTemplateLoads(t *testing.T) {
	loader, parts := loadHTMLTemplate, htmlParts
	t.Cleanup(func() { loadHTMLTemplate, htmlParts = loader, parts })
	htmlParts = nil
	transient := errors.New("temporary download failure")
	calls := 0
	loadHTMLTemplate = func() (string, error) {
		calls++
		switch calls {
		case 1:
			return "", transient
		case 2:
			return "broken", nil
		default:
			return "<html>" + constant.ReplacedStr + "</html>", nil
		}
	}
	r := &result.Result{Name: "test"}
	require.ErrorIs(t, HTML(r, io.Discard), transient)
	require.ErrorIs(t, HTML(r, io.Discard), ErrTemplateInvalid)
	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			var out bytes.Buffer
			if err := HTML(r, &out); err != nil || !bytes.Contains(out.Bytes(), []byte(`"name":"test"`)) {
				t.Errorf("render returned %q, %v", out.String(), err)
			}
		})
	}
	workers.Wait()
	require.Equal(t, 3, calls)
}
