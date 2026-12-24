//go:build !js && !wasm

package printer

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/Zxilly/go-size-analyzer/internal/entity/marshaler"
)

// MaxJSONIndent bounds the per-level padding in a JSON report.
const MaxJSONIndent = 64

// ValidateJSONIndent accepts compact output (nil) or a bounded number of spaces.
func ValidateJSONIndent(indent *int) error {
	if indent != nil && (*indent < 0 || *indent > MaxJSONIndent) {
		return fmt.Errorf("--indent must be between 0 and %d", MaxJSONIndent)
	}
	return nil
}

type JSONOption struct {
	Indent        *int
	HideDetail    bool
	FileDetail    bool
	EscapeForHTML bool
}

func JSON(r any, writer io.Writer, options *JSONOption) error {
	if err := ValidateJSONIndent(options.Indent); err != nil {
		return err
	}
	slog.Info("JSON encoding...")

	jsonOptions := []json.Options{
		json.DefaultOptionsV2(),
		json.Deterministic(true),
		jsontext.EscapeForHTML(options.EscapeForHTML),
	}
	if options.Indent != nil {
		jsonOptions = append(jsonOptions, jsontext.WithIndent(strings.Repeat(" ", *options.Indent)))
	}
	if options.HideDetail {
		jsonOptions = append(jsonOptions, json.WithMarshalers(marshaler.GetFileCompactMarshaler()))
	} else if options.FileDetail {
		jsonOptions = append(jsonOptions, json.WithMarshalers(marshaler.GetFileDetailMarshaler()))
	}

	err := json.MarshalWrite(writer, r, jsonOptions...)

	slog.Info("JSON encoded")

	return err
}
