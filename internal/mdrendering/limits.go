package mdrendering

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"math"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/patrickdappollonio/http-server/internal/common"
	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/extension"
	extensionast "github.com/yuin/goldmark/extension/ast"
	"github.com/yuin/goldmark/parser"
	"github.com/yuin/goldmark/text"
	"github.com/yuin/goldmark/util"
)

// The limits that don't depend on the size allowed for a file.
const (
	maxNesting = 40
	maxTime    = 3 * time.Second

	// The parser works on a paragraph as a whole, with no way to stop it, and
	// the time that takes grows with the square of the lines.
	maxParagraphLines = 10_000

	// The parser sorts the footnotes that have a reference, with no way to stop
	// it, and the time that takes grows with the square of their number.
	maxFootnoteReferences = 10_000

	// The parser compares every escaped pipe in the code of a table with all
	// the others, with no way to stop it.
	maxEscapedPipes = 2_000
)

// ErrOverLimit is returned for Markdown that takes too much to turn into a page.
var ErrOverLimit = errors.New("over a limit")

// ErrOverTime is the ErrOverLimit of Markdown that takes too long, which also
// depends on what else the computer is doing.
var ErrOverTime = fmt.Errorf("%w: it takes longer than %s", ErrOverLimit, maxTime)

// Limits say how much a Markdown file can take to be turned into a page.
type Limits struct {
	// Size is the largest file, in bytes.
	Size int64

	cells       int64 // in all tables
	nestedLines int64 // each line counts once for every block that is open on it
	output      int64 // in bytes
}

// LimitsFor returns the limits for files of up to size bytes. The rest of them
// grow and shrink with it.
func LimitsFor(size int64) Limits {
	inProportion := func(limit float64) int64 {
		const forSize = 128 << 10
		return int64(min(limit*float64(size)/forSize, math.MaxInt64/2))
	}

	return Limits{
		Size:        min(size, math.MaxInt64-1), // callers read one byte more to notice a larger file
		cells:       inProportion(100_000),
		nestedLines: inProportion(500_000),
		output:      inProportion(8 << 20),
	}
}

// Convert returns source as HTML, or ErrOverLimit for a file over one of limits.
func Convert(source []byte, limits Limits, options ...goldmark.Option) (page []byte, err error) { //nolint:nonamedreturns // set after a panic
	if int64(len(source)) > limits.Size {
		return nil, fmt.Errorf("%w: it is larger than %s", ErrOverLimit, common.Humansize(limits.Size))
	}

	reader := text.NewReader(source)

	// Go keeps a stopped timer for a while, and what its function refers to
	var late atomic.Bool
	defer time.AfterFunc(maxTime, func() { late.Store(true) }).Stop()

	m := &meter{Context: parser.NewContext(), late: &late, reader: reader, limits: limits, left: limits}

	// goldmark can't be told to stop, and goes on after a write fails
	defer func() {
		switch stopped := recover().(type) {
		case nil:
		case overLimit:
			page, err = nil, fmt.Errorf("%w: %s", ErrOverLimit, stopped)
		case overTime:
			page, err = nil, ErrOverTime
		default:
			panic(stopped)
		}
	}()

	md := goldmark.New(append(options, goldmark.WithParserOptions(
		parser.WithParagraphTransformers(util.Prioritized(m, beforeTables)),
		parser.WithInlineParsers(util.Prioritized(m, beforeCode)),
	))...)
	document := md.Parser().Parse(reader, parser.WithContext(m))

	var w bytes.Buffer
	err = md.Renderer().Render(&meteredWriter{Writer: bufio.NewWriter(&w), meter: m}, source, document)
	return w.Bytes(), err //nolint:wrapcheck // callers name the file
}

// overLimit is the panic that ends a conversion, and says which limit it is over.
type overLimit string

// overTime is the panic that ends a conversion that takes too long.
type overTime struct{}

// meter stops a conversion that goes over a limit. The parser uses it as its
// context, so it sees every block that opens and every line.
type meter struct {
	parser.Context
	late    *atomic.Bool // whether the time is up
	reader  text.Reader  // of the blocks
	line    int          // the last one counted
	limits  Limits
	left    Limits
	escapes int // escaped pipes in all tables
}

func (m *meter) checkTime() {
	if m.late.Load() {
		panic(overTime{})
	}
}

// Get implements parser.Context. The parser calls it for each bracket, and
// text full of brackets is what takes it the longest.
//
//nolint:ireturn // parser.Context has this signature
func (m *meter) Get(key parser.ContextKey) any {
	m.checkTime()
	return m.Context.Get(key)
}

// beforeCode is a priority ahead of the one that looks for code in a line.
const beforeCode = 99

// Trigger implements parser.InlineParser. At each of these characters the parser
// can read the rest of the paragraph, and tells the context nothing as it does.
func (m *meter) Trigger() []byte { return []byte{'`', '~', '<'} }

// Parse implements parser.InlineParser. It leaves the text to the other parsers.
//
//nolint:ireturn // parser.InlineParser has this signature
func (m *meter) Parse(ast.Node, text.Reader, parser.Context) ast.Node {
	m.checkTime()
	return nil
}

// Set implements parser.Context. The parser keeps the references to footnotes
// it has found so far here.
func (m *meter) Set(key parser.ContextKey, value any) {
	if references, ok := value.([]*extensionast.FootnoteLink); ok && len(references) > maxFootnoteReferences {
		panic(overLimit(fmt.Sprintf("it has more than %d references to footnotes", maxFootnoteReferences)))
	}

	m.Context.Set(key, value)
}

// OpenedBlocks implements parser.Context. The parser calls it for each line,
// and keeps a record of every block in it.
func (m *meter) OpenedBlocks() []parser.Block {
	m.checkTime()

	blocks := m.Context.OpenedBlocks()

	if len(blocks) > 0 {
		// A table is a paragraph until its last line
		last, ok := blocks[len(blocks)-1].Node.(*ast.Paragraph)
		if ok && last.Lines().Len() == maxParagraphLines+1 && !m.startsTable(last.Lines()) {
			panic(overLimit(fmt.Sprintf("it has a paragraph of more than %d lines", maxParagraphLines)))
		}
	}

	// The parser asks again on a line where a block opens or closes
	line, _ := m.reader.Position()
	if line == m.line {
		return blocks
	}
	m.line = line

	m.left.nestedLines -= int64(len(blocks))
	if m.left.nestedLines < 0 {
		panic(overLimit("it has too many lines inside nested quotes, lists or callouts"))
	}

	return blocks
}

// PushDelimiter implements parser.Context. The parser compares each mark of
// emphasis with the ones before it, and tells the context nothing as it does.
func (m *meter) PushDelimiter(d *parser.Delimiter) {
	m.checkTime()
	d.Processor = timedProcessor{DelimiterProcessor: d.Processor, meter: m}
	m.Context.PushDelimiter(d)
}

// RemoveDelimiter implements parser.Context. The parser calls it for a mark
// that ends nothing, after a look at all the ones before it.
func (m *meter) RemoveDelimiter(d *parser.Delimiter) {
	m.checkTime()
	m.Context.RemoveDelimiter(d)
}

// timedProcessor checks the time whenever two marks of emphasis are compared.
type timedProcessor struct {
	parser.DelimiterProcessor
	meter *meter
}

func (p timedProcessor) CanOpenCloser(opener, closer *parser.Delimiter) bool {
	p.meter.checkTime()
	return p.DelimiterProcessor.CanOpenCloser(opener, closer)
}

// SetOpenedBlocks implements parser.Context.
func (m *meter) SetOpenedBlocks(blocks []parser.Block) {
	m.Context.SetOpenedBlocks(blocks)

	nesting := 0
	for i, block := range blocks {
		switch block.Node.(type) {
		case *ast.Blockquote:
			// The text of a callout is read as a quote inside it
			if i > 0 && blocks[i-1].Node.Kind() == KindAdmonition {
				continue
			}
			nesting++
		case *Admonition, *ast.List, *extensionast.DefinitionList, *extensionast.Footnote:
			nesting++
		}
	}

	if nesting > maxNesting {
		panic(overLimit(fmt.Sprintf("it has more than %d levels of nested quotes, lists or callouts", maxNesting)))
	}
}

// beforeTables is a priority ahead of the one that turns paragraphs into tables.
const beforeTables = 199

// tableAt returns the table that begins with line i, its line of dashes, and
// the line of names before it. It returns nil if they begin none.
func tableAt(lines *text.Segments, i int, reader text.Reader) *extensionast.Table {
	start := ast.NewParagraph()
	start.Lines().Append(lines.At(i - 1))
	start.Lines().Append(lines.At(i))

	parent := ast.NewDocument()
	parent.AppendChild(parent, start)
	extension.NewTableParagraphTransformer().Transform(start, reader, parser.NewContext())

	table, _ := parent.FirstChild().(*extensionast.Table)
	return table
}

// startsTable returns true if the first of lines becomes the title of a table.
// The parser first takes link definitions out, which begin with a bracket.
func (m *meter) startsTable(lines *text.Segments) bool {
	first := lines.At(0)
	title := bytes.TrimLeft(first.Value(m.reader.Source()), " \t")
	return !bytes.HasPrefix(title, []byte("[")) && tableAt(lines, 1, m.reader) != nil
}

// Transform implements parser.ParagraphTransformer. It counts the cells that
// paragraph would have as a table: a short line makes a whole row of them.
func (m *meter) Transform(paragraph *ast.Paragraph, reader text.Reader, _ parser.Context) {
	lines := paragraph.Lines()

	for i := 1; i < lines.Len(); i++ {
		table := tableAt(lines, i, reader)
		if table == nil {
			continue
		}

		rows := lines.Sliced(i-1, lines.Len())

		m.left.cells -= int64(len(table.Alignments)) * int64(len(rows)-1)
		if m.left.cells < 0 {
			panic(overLimit(fmt.Sprintf("it has more than %d table cells", m.limits.cells)))
		}

		for _, row := range rows {
			m.escapes += bytes.Count(row.Value(reader.Source()), []byte(`\|`))
		}
		if m.escapes > maxEscapedPipes {
			panic(overLimit(fmt.Sprintf("it has more than %d escaped pipes in tables", maxEscapedPipes)))
		}

		return
	}
}

// meteredWriter stops a conversion that writes more than its limit.
type meteredWriter struct {
	*bufio.Writer
	meter *meter
}

func (w *meteredWriter) count(size int) {
	w.meter.checkTime()

	w.meter.left.output -= int64(size)
	if w.meter.left.output < 0 {
		panic(overLimit("its page is larger than " + common.Humansize(w.meter.limits.output)))
	}
}

func (w *meteredWriter) Write(p []byte) (int, error) {
	w.count(len(p))
	return w.Writer.Write(p) //nolint:wrapcheck // a writer passes errors on as they are
}

func (w *meteredWriter) WriteString(s string) (int, error) {
	w.count(len(s))
	return w.Writer.WriteString(s) //nolint:wrapcheck // a writer passes errors on as they are
}

func (w *meteredWriter) WriteByte(c byte) error {
	w.count(1)
	return w.Writer.WriteByte(c) //nolint:wrapcheck // a writer passes errors on as they are
}

func (w *meteredWriter) WriteRune(r rune) (int, error) {
	w.count(utf8.RuneLen(r))
	return w.Writer.WriteRune(r) //nolint:wrapcheck // a writer passes errors on as they are
}
