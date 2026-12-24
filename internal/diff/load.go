package diff

import (
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/Zxilly/go-size-analyzer/internal"
	"github.com/Zxilly/go-size-analyzer/internal/printer"
	"github.com/Zxilly/go-size-analyzer/internal/utils"
)

type Options struct {
	internal.Options

	OldTarget string
	NewTarget string

	Format string

	Indent *int
}

func formatAnalyzer(analyzers []string) string {
	if len(analyzers) == 0 {
		return "none"
	}

	return strings.Join(analyzers, ", ")
}

func Diff(writer io.Writer, options Options) error {
	if err := printer.ValidateJSONIndent(options.Indent); err != nil {
		return err
	}
	oldResult, err := autoLoadFile(options.OldTarget, options.Options)
	if err != nil {
		return err
	}

	newResult, err := autoLoadFile(options.NewTarget, options.Options)
	if err != nil {
		return err
	}

	if !requireAnalyzeModeSame(oldResult, newResult) {
		slog.Warn("The analyze mode of the two files is different")
		slog.Warn(fmt.Sprintf("%s: %s", options.NewTarget, formatAnalyzer(newResult.Analyzers)))
		slog.Warn(fmt.Sprintf("%s: %s", options.OldTarget, formatAnalyzer(oldResult.Analyzers)))
	}

	diff := newDiffResult(newResult, oldResult)

	switch options.Format {
	case printer.FormatJSON:
		return printer.JSON(&diff, writer, &printer.JSONOption{
			Indent: options.Indent,
		})
	case printer.FormatText:
		return text(&diff, writer)
	default:
		return fmt.Errorf("format %s is not supported in diff mode", options.Format)
	}
}

func autoLoadFile(name string, options internal.Options) (*commonResult, error) {
	reader, err := utils.OpenBinary(name)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", name, err)
	}
	defer func() {
		if err := reader.Close(); err != nil {
			slog.Warn("failed to close file", "error", err)
		}
	}()

	r := new(commonResult)
	if utils.DetectJSON(reader) {
		err = json.UnmarshalRead(utils.NewReaderAtAdapter(reader), r)
		if err != nil {
			return nil, fmt.Errorf("decode json %s: %w", name, err)
		}

		return r, nil
	}

	fullResult, err := internal.Analyze(
		name,
		reader,
		uint64(reader.Len()),
		options)
	if err != nil {
		return nil, fmt.Errorf("analyze %s: %w", name, err)
	}

	return fromResult(fullResult), nil
}
