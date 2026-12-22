package embedded

import (
	"bytes"
	"fmt"
	"html/template"
	"io/fs"
	"log"
	"path/filepath"
	"time"
	"unsafe"

	"github.com/element-of-surprise/coercion/internal/pluginjson"
	"github.com/element-of-surprise/coercion/workflow"

	"github.com/go-json-experiment/json"
	"github.com/tidwall/pretty"
)

// Tmpls is a collection of templates that were embedded in the binary.
var Tmpls = template.New("")

func init() {
	walkErr := fs.WalkDir(
		FS,
		"tmpl",
		func(path string, d fs.DirEntry, err error) error {
			if d.IsDir() {
				return nil
			}

			tmplText, err := fs.ReadFile(FS, path)
			if err != nil {
				return fmt.Errorf("reading embedded template failed(%s): %w", path, err)
			}

			log.Println(filepath.Base(path))
			Tmpls, err = Tmpls.New(filepath.Base(path)).Funcs(
				template.FuncMap{
					"completedPlan":      calcCompleted[*workflow.Plan],
					"completedBlock":     calcCompleted[*workflow.Block],
					"completedChecks":    calcCompleted[*workflow.Checks],
					"completedSequences": calcCompleted[[]*workflow.Sequence],
					"completedSequence":  calcCompleted[*workflow.Sequence],
					"attemptStatus":      attemptStatus,
					"banner":             banner,
					"time":               timeOutput,
					"statusColor":        statusColor,
					"mod":                mod,
					"isZeroTime":         isZeroTime,
					"jsonMarshal":        jsonMarshal,
					"asSequence":         asSequence,
				},
			).Parse(string(tmplText))
			if err != nil {
				return fmt.Errorf("parsing template failed(%s): %w", path, err)
			}
			return nil
		},
	)
	if walkErr != nil {
		panic(walkErr)
	}
}

type supportedCalcs interface {
	*workflow.Plan | *workflow.Block | *workflow.Checks | *workflow.Sequence | []*workflow.Sequence
}

type completed struct {
	// Total is the total number of items.
	Total int
	// Completed is the number of items that are in a completed state.
	Completed int
	// Failed is the number of items that are in a failed state.
	Failed int
	// Cancelled is the number of items that are in a cancelled state.
	Cancelled int
	// Running is the number of items that are in a running state.
	Running int
	// Percent is the percentage of items that are done (see Done). It sets the progress bar's width, which must agree
	// with its Done/Total label.
	Percent int
}

// Done is the number of items that have a final state: Completed, Failed or Cancelled.
func (c completed) Done() int {
	return c.Completed + c.Failed + c.Cancelled
}

func (c completed) Color() template.HTMLAttr {
	if c.Failed > 0 {
		return template.HTMLAttr("red")
	}
	if c.Running > 0 {
		return template.HTMLAttr("yellow")
	}
	if c.Cancelled > 0 {
		return template.HTMLAttr("orange")
	}
	return template.HTMLAttr("green")
}

// calcCompleted calculates the number of completed items in a workflow object,
// and returns the number of completed items and the total number of items.
func calcCompleted[T supportedCalcs](v T) completed {
	var a any = v

	c := completed{}
	switch x := a.(type) {
	case *workflow.Plan:
		for _, b := range x.Blocks {
			switch b.State.Get().Status {
			case workflow.Completed:
				c.Completed++
			case workflow.Running:
				c.Running++
			case workflow.Failed:
				c.Failed++
			case workflow.Cancelled:
				c.Cancelled++
			}
		}
		c.Total = len(x.Blocks)
	case *workflow.Block:
		for _, seq := range x.Sequences {
			switch seq.State.Get().Status {
			case workflow.Running:
				c.Running++
			case workflow.Failed:
				c.Failed++
			case workflow.Cancelled:
				c.Cancelled++
			case workflow.Completed:
				c.Completed++
			}
		}
		c.Total = len(x.Sequences)
	case *workflow.Checks:
		for _, act := range x.Actions {
			switch act.State.Get().Status {
			case workflow.Running:
				c.Running++
			case workflow.Failed:
				c.Failed++
			case workflow.Cancelled:
				c.Cancelled++
			case workflow.Completed:
				c.Completed++
			}
		}
		c.Total = len(x.Actions)
	case []*workflow.Sequence:
		for _, seq := range x {
			switch seq.State.Get().Status {
			case workflow.Running:
				c.Running++
			case workflow.Failed:
				c.Failed++
			case workflow.Cancelled:
				c.Cancelled++
			case workflow.Completed:
				c.Completed++
			}
		}
		c.Total = len(x)
	case *workflow.Sequence:
		for _, act := range x.Actions {
			switch act.State.Get().Status {
			case workflow.Running:
				c.Running++
			case workflow.Failed:
				c.Failed++
			case workflow.Cancelled:
				c.Cancelled++
			case workflow.Completed:
				c.Completed++
			}
		}
		c.Total = len(x.Actions)
	default:
		panic("unsupported type")
	}
	if c.Total > 0 {
		c.Percent = (c.Done() * 100) / c.Total
	}
	return c
}

func asSequence(b *workflow.DeferBatch) *workflow.Sequence {
	return &b.Sequence
}

func attemptStatus(a *workflow.Attempt) string {
	if a.Err != nil {
		return "Failed"
	}
	return "Success"
}

func banner() template.HTML {
	b, err := FS.ReadFile("imgs/banner_img.svg")
	if err != nil {
		panic(err)
	}
	return template.HTML(b)
}

func timeOutput(t time.Time) string {
	t = t.UTC()
	return t.Format("2006-01-02 15:04:05 UTC")
}

func statusColor(s workflow.Status) template.HTMLAttr {
	switch s {
	case workflow.NotStarted:
		return template.HTMLAttr("gray")
	case workflow.Failed:
		return template.HTMLAttr("red")
	case workflow.Completed:
		return template.HTMLAttr("green")
	case workflow.Cancelled:
		return template.HTMLAttr("orange")
	default:
		return template.HTMLAttr("blue")
	}
}

func mod(a int) int {
	return a % 2
}

func isZeroTime(t time.Time) bool {
	return t.IsZero()
}

var prettyOpts = &pretty.Options{
	Width:    80,
	Indent:   "\t",
	SortKeys: false,
}

func jsonMarshal(v any) template.HTML {
	if v == nil {
		return ""
	}

	b, err := json.Marshal(v, pluginjson.LegacyFormatTags())
	if err != nil {
		return template.HTML(fmt.Sprintf("error marshalling JSON: %v", err))
	}

	b = pretty.PrettyOptions(b, prettyOpts)

	return template.HTML(bytesToStr(replaceAll(b)))
}

func replaceAll(b []byte) []byte {
	b = bytes.ReplaceAll(b, []byte("\n"), []byte("<br />"))
	b = bytes.ReplaceAll(b, []byte(`\n`), []byte("\n"))
	b = bytes.ReplaceAll(b, []byte(`\t`), []byte("\t"))
	return b
}

func bytesToStr(b []byte) string {
	return unsafe.String(unsafe.SliceData(b), len(b))
}
