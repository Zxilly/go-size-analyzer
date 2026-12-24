//go:build !wasm

package main

import (
	"log/slog"

	"github.com/alecthomas/kong"

	gsv "github.com/Zxilly/go-size-analyzer"
	"github.com/Zxilly/go-size-analyzer/internal/utils"
	"github.com/Zxilly/go-size-analyzer/internal/webui"
)

var Options struct {
	Verbose bool    `help:"Verbose output"`
	Format  *string `short:"f" enum:"text,json,html,svg" help:"Output format: text|json|html|svg. If omitted, inferred from -o extension (.txt/.json/.html/.svg); otherwise text."`

	NoDisasm bool `help:"Skip disassembly pass"`
	NoSymbol bool `help:"Skip symbol pass"`
	NoDwarf  bool `help:"Skip dwarf pass"`

	HideSections bool `help:"Hide sections" group:"text"`
	HideMain     bool `help:"Hide main package" group:"text"`
	HideStd      bool `help:"Hide standard library" group:"text"`

	Indent          *int `help:"Indentation for json output" group:"json"`
	Compact         bool `help:"Hide function details, replacement with size" group:"json"`
	CoverageDetails bool `help:"Include physical ranges, owners, analyzer provenance, and sampled function references" group:"json"`

	Width       int `help:"Width of the svg treemap" default:"1028" group:"svg"`
	Height      int `help:"Height of the svg treemap" default:"640" group:"svg"`
	MarginBox   int `help:"Margin between boxes" default:"4" group:"svg"`
	PaddingBox  int `help:"Padding between box border and content" default:"4" group:"svg"`
	PaddingRoot int `help:"Padding around root content" default:"32" group:"svg"`

	Web         bool                  `long:"web" help:"use web interface to explore the details" group:"web"`
	Listen      string                `long:"listen" help:"Listen address; use 0.0.0.0:8080 to allow remote access" default:"127.0.0.1:8080" group:"web"`
	Open        bool                  `long:"open" help:"Open browser" group:"web"`
	UpdateCache webui.UpdateCacheFlag `long:"update-cache" help:"Update the cache file for the web UI" group:"web"`

	Tui bool `long:"tui" help:"Use terminal interface to explore the details" group:"tui"`

	Imports bool `long:"imports" help:"Try analyze package imports from source" group:"imports"`

	BatchDir       string `help:"Write one report per input to this directory instead of comparing files (default format JSON)."`
	Jobs           int    `help:"Maximum simultaneous analyses with --batch-dir (default 2)."`
	BatchMemoryMiB int64  `name:"batch-memory-mib" help:"Soft admission budget in MiB for concurrent inputs (default Go memory limit)."`

	Output []string `short:"o" sep:"none" help:"Write to file. Either a single path (format inferred from extension or from -f; -f conflicting with extension is an error), or one or more FORMAT=PATH pairs to emit multiple formats from a single run, e.g. -o json=a.json -o svg=a.svg. Use '-' as PATH for stdout (at most once)."`

	Version kong.VersionFlag `help:"Show version"`

	Binary     string   `arg:"" name:"file" required:"" help:"Binary file to analyze or result json file for diff" type:"existingfile"`
	DiffTarget string   `arg:"" name:"diff file" optional:"" help:"New binary file or result json file to compare, optional" type:"existingfile"`
	More       []string `arg:"" name:"additional files" optional:"" help:"Additional binaries for --batch-dir." type:"existingfile"`
}

func parseCommandLine() {
	kong.Parse(&Options,
		kong.Name("gsa"),
		kong.Description("A tool for determining the extent to "+
			"which dependencies contribute to the bloated size of compiled Go binaries."),
		kong.UsageOnError(),
		kong.ConfigureHelp(kong.HelpOptions{
			Summary:      true,
			NoAppSummary: true,
		}),
		kong.Help(func(options kong.HelpOptions, ctx *kong.Context) error {
			return kong.DefaultHelpPrinter(options, ctx)
		}),
		kong.ExplicitGroups([]kong.Group{
			{
				Key:   "text",
				Title: "Text output options",
			},
			{
				Key:   "json",
				Title: "Json output options",
			},
			{
				Key:   "web",
				Title: "Web interface options",
			},
			{
				Key:   "svg",
				Title: "Svg output options",
			},
			{
				Key:   "tui",
				Title: "Terminal interface options",
			},
			{
				Key:   "imports",
				Title: "Imports analysis options",
			},
		}),
		kong.Vars{
			"version": gsv.SprintVersion(),
		},
		kong.PostBuild(func(k *kong.Kong) error {
			_, showCache := any(webui.UpdateCacheFlag(true)).(interface {
				BeforeReset(*kong.Kong, kong.Vars) error
			})
			for _, f := range k.Model.Flags {
				if f.Name == "update-cache" {
					f.Hidden = !showCache
				}
			}
			return nil
		}),
	)

	if Options.Verbose {
		utils.InitLogger(slog.LevelDebug)
	} else {
		utils.InitLogger(slog.LevelInfo)
	}
}
