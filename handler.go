/*
Package tint implements a zero-dependency [slog.Handler] that writes tinted
(colorized) logs. The output format is inspired by the [zerolog.ConsoleWriter]
and [slog.TextHandler].

The output format can be customized using [Options], which is a drop-in
replacement for [slog.HandlerOptions].

# Customize Attributes

Options.ReplaceAttr can be used to alter or drop attributes.
If set, it is called on each non-group attribute before it is logged.
See [slog.HandlerOptions] for details.

Create a new logger with a custom TRACE level:

	const LevelTrace = slog.LevelDebug - 4

	w := os.Stderr
	logger := slog.New(tint.NewTextHandler(w, &tint.Options{
		Level: LevelTrace,
		ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
			if a.Key == slog.LevelKey && len(groups) == 0 {
				level, ok := a.Value.Any().(slog.Level)
				if ok && level <= LevelTrace {
					return tint.Attr(13, slog.String(a.Key, "TRC"))
				}
			}
			return a
		},
	}))

Create a new logger that doesn't write the time:

	w := os.Stderr
	logger := slog.New(
		tint.NewTextHandler(w, &tint.Options{
			ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
				if a.Key == slog.TimeKey && len(groups) == 0 {
					return slog.Attr{}
				}
				return a
			},
		}),
	)

Create a new logger that writes all errors in red:

	w := os.Stderr
	logger := slog.New(
		tint.NewTextHandler(w, &tint.Options{
			ReplaceAttr: func(groups []string, a slog.Attr) slog.Attr {
				if a.Value.Kind() == slog.KindAny {
					if _, ok := a.Value.Any().(error); ok {
						return tint.Attr(9, a)
					}
				}
				return a
			},
		}),
	)

# Automatically Enable Colors

Colors are enabled by default. Use the Options.NoColor field to disable
color output. To automatically enable colors based on terminal capabilities, use
e.g., the [go-isatty] package:

	w := os.Stderr
	logger := slog.New(
		tint.NewTextHandler(w, &tint.Options{
			NoColor: !isatty.IsTerminal(w.Fd()),
		}),
	)

# Windows Support

Color support on Windows can be added by using e.g., the [go-colorable] package:

	w := os.Stderr
	logger := slog.New(
		tint.NewTextHandler(colorable.NewColorable(w), nil),
	)

[zerolog.ConsoleWriter]: https://pkg.go.dev/github.com/rs/zerolog#ConsoleWriter
[go-isatty]: https://pkg.go.dev/github.com/mattn/go-isatty
[go-colorable]: https://pkg.go.dev/github.com/mattn/go-colorable
*/
package tint

import (
	"bytes"
	"context"
	"encoding"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// ANSI modes
	ansiEsc          byte   = '\u001b'
	ansiReset        string = "\u001b[0m"
	ansiFaint        string = "\u001b[2m"
	ansiResetFaint   string = "\u001b[22m"
	ansiBrightRed    string = "\u001b[91m"
	ansiBrightYellow string = "\u001b[93m"
	ansiBrightBlue   string = "\u001b[94m"
	ansiBrightCyan   string = "\u001b[96m"

	errKey string = "err"

	defaultLevel      slog.Level = slog.LevelInfo
	defaultTimeFormat string     = time.StampMilli

	noColor int16 = -1
)

// Options for a slog.Handler that writes tinted logs.
// A zero Options consists entirely of default values.
//
// Options can be used as a drop-in replacement for [slog.HandlerOptions].
type Options struct {
	// Enable source code location (Default: false)
	AddSource bool

	// Minimum level to log (Default: slog.LevelInfo)
	Level slog.Leveler

	// ReplaceAttr is called to rewrite each non-group attribute before it is logged.
	// See https://pkg.go.dev/log/slog#HandlerOptions for details.
	ReplaceAttr func(groups []string, attr slog.Attr) slog.Attr

	// Time format (Default: RFC3339 format with milliseconds)
	TimeFormat string

	// Disable color (Default: false)
	NoColor bool
}

// textHandler implements a [slog.Handler].
type textHandler struct {
	attrsPrefix string
	groupPrefix string
	groups      []string

	mu *sync.Mutex
	w  io.Writer

	opts Options
}

// NewTextHandler creates a [slog.Handler] that writes tinted logs to Writer w,
// using the given options. If opts is nil, the default options are used.
func NewTextHandler(w io.Writer, opts *Options) slog.Handler {
	var o Options
	if opts != nil {
		o = *opts
	}
	if o.Level == nil {
		o.Level = defaultLevel
	}
	if o.TimeFormat == "" {
		o.TimeFormat = defaultTimeFormat
	}

	return &textHandler{
		mu:   &sync.Mutex{},
		w:    w,
		opts: o,
	}
}

func (h *textHandler) clone() *textHandler {
	return &textHandler{
		attrsPrefix: h.attrsPrefix,
		groupPrefix: h.groupPrefix,
		groups:      slices.Clip(h.groups),
		mu:          h.mu, // mutex shared among all clones of this handler
		w:           h.w,
		opts:        h.opts,
	}
}

func (h *textHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= h.opts.Level.Level()
}

func (h *textHandler) Handle(_ context.Context, r slog.Record) error {
	// get a buffer from the sync pool
	buf := newBuffer()
	defer buf.release()

	rep := h.opts.ReplaceAttr

	// write time
	if !r.Time.IsZero() {
		if rep == nil {
			h.appendTintTime(buf, r.Time, noColor)
			buf.writeByte(' ')
		} else {
			val := r.Time.Round(0) // strip monotonic to match Attr behavior
			if a := rep(nil, slog.Time(slog.TimeKey, val)); a.Key != "" {
				val, color := h.resolve(a.Value, noColor)
				if val.Kind() == slog.KindTime {
					h.appendTintTime(buf, val.Time(), color)
				} else {
					h.appendTintValue(buf, val, false, color, true)
				}
				buf.writeByte(' ')
			}
		}
	}

	// write level
	if rep == nil {
		h.appendTintLevel(buf, r.Level, noColor)
		buf.writeByte(' ')
	} else if a := rep(nil, slog.Any(slog.LevelKey, r.Level)); a.Key != "" {
		val, color := h.resolve(a.Value, noColor)
		if val.Kind() == slog.KindAny {
			if lvlVal, ok := val.Any().(slog.Level); ok {
				h.appendTintLevel(buf, lvlVal, color)
			} else {
				h.appendTintValue(buf, val, false, color, false)
			}
		} else {
			h.appendTintValue(buf, val, false, color, false)
		}
		buf.writeByte(' ')
	}

	// write source
	if h.opts.AddSource {
		fs := runtime.CallersFrames([]uintptr{r.PC})
		f, _ := fs.Next()
		if f.File != "" {
			if rep == nil {
				if h.opts.NoColor {
					appendSource(buf, f.File, f.Line)
				} else {
					buf.writeString(ansiFaint)
					appendSource(buf, f.File, f.Line)
					buf.writeString(ansiReset)
				}
				buf.writeByte(' ')
			} else if a := rep(nil, slog.Any(slog.SourceKey, &slog.Source{
				Function: f.Function,
				File:     f.File,
				Line:     f.Line,
			})); a.Key != "" {
				val, color := h.resolve(a.Value, noColor)
				h.appendTintValue(buf, val, false, color, true)
				buf.writeByte(' ')
			}
		}
	}

	// write message
	if rep == nil {
		appendString(buf, r.Message, true, false)
		buf.writeByte(' ')
	} else if a := rep(nil, slog.String(slog.MessageKey, r.Message)); a.Key != "" {
		val, color := h.resolve(a.Value, noColor)
		h.appendTintValue(buf, val, false, color, false)
		buf.writeByte(' ')
	}

	// write handler attributes
	if len(h.attrsPrefix) > 0 {
		buf.writeString(h.attrsPrefix)
	}

	// write attributes
	groups := slices.Clip(h.groups)
	r.Attrs(func(attr slog.Attr) bool {
		h.appendAttr(buf, attr, h.groupPrefix, groups, noColor)
		return true
	})

	if len(*buf) == 0 {
		buf.writeByte('\n')
	} else {
		(*buf)[len(*buf)-1] = '\n' // replace last space with newline
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	_, err := h.w.Write(*buf)
	return err
}

func (h *textHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	if len(attrs) == 0 {
		return h
	}

	buf := newBuffer()
	defer buf.release()

	buf.writeString(h.attrsPrefix)
	l := len(*buf)

	// write attributes to buffer
	groups := slices.Clip(h.groups)
	for _, attr := range attrs {
		h.appendAttr(buf, attr, h.groupPrefix, groups, noColor)
	}

	if len(*buf) == l {
		return h
	}

	c := h.clone()
	c.attrsPrefix = string(*buf)
	return c
}

func (h *textHandler) WithGroup(name string) slog.Handler {
	if name == "" {
		return h
	}
	c := h.clone()
	c.groupPrefix += name + "."
	if h.opts.ReplaceAttr != nil {
		c.groups = append(c.groups, name)
	}
	return c
}

func (h *textHandler) appendTintTime(buf *buffer, t time.Time, color int16) {
	if h.opts.NoColor {
		h.appendTime(buf, t)
		return
	}

	switch {
	case color < 0:
		buf.writeString(ansiFaint)
	default:
		appendSGR(buf, uint8(color), true)
	}
	h.appendTime(buf, t)
	buf.writeString(ansiReset)
}

func (h *textHandler) appendTime(buf *buffer, t time.Time) {
	if h.opts.TimeFormat == "" {
		*buf = appendRFC3339Millis(*buf, t)
	} else {
		*buf = t.AppendFormat(*buf, h.opts.TimeFormat)
	}
}

func (h *textHandler) appendTintLevel(buf *buffer, level slog.Level, color int16) {
	if !h.opts.NoColor {
		if color >= 0 {
			appendSGR(buf, uint8(color), false)
		} else {
			switch {
			case level < slog.LevelInfo:
				buf.writeString(ansiBrightBlue)
			case level < slog.LevelWarn:
				buf.writeString(ansiBrightCyan)
			case level < slog.LevelError:
				buf.writeString(ansiBrightYellow)
			default:
				buf.writeString(ansiBrightRed)
			}
		}
	}

	var delta slog.Level
	switch {
	case level < slog.LevelInfo:
		buf.writeString("DBG")
		delta = level - slog.LevelDebug
	case level < slog.LevelWarn:
		buf.writeString("INF")
		delta = level - slog.LevelInfo
	case level < slog.LevelError:
		buf.writeString("WRN")
		delta = level - slog.LevelWarn
	default:
		buf.writeString("ERR")
		delta = level - slog.LevelError
	}

	if delta != 0 {
		if delta > 0 {
			buf.writeByte('+')
		}
		*buf = strconv.AppendInt(*buf, int64(delta), 10)
	}

	if !h.opts.NoColor {
		buf.writeString(ansiReset)
	}
}

// appendSource appends "<dir>/<file>:<line>", where dir is the last element of
// the directory of path.
func appendSource(buf *buffer, path string, line int) {
	dir, file := filepath.Split(path)
	dir = filepath.Base(dir)
	if filepath.Separator != '/' || dir == "." || dir == "/" || file == "" || file == "." || file == ".." {
		buf.writeString(filepath.Join(dir, file))
	} else {
		// same as filepath.Join, but without allocating
		buf.writeString(dir)
		buf.writeByte('/')
		buf.writeString(file)
	}
	buf.writeByte(':')
	*buf = strconv.AppendInt(*buf, int64(line), 10)
}

func (h *textHandler) resolve(val slog.Value, inheritedColor int16) (resolvedVal slog.Value, color int16) {
	if !h.opts.NoColor && val.Kind() == slog.KindLogValuer {
		if tintVal, ok := val.Any().(tintValue); ok {
			return tintVal.Value.Resolve(), int16(tintVal.Color)
		}
	}
	return val.Resolve(), inheritedColor
}

func (h *textHandler) appendAttr(buf *buffer, attr slog.Attr, prefix string, groups []string, color int16) {
	attr.Value, color = h.resolve(attr.Value, color)
	rep := h.opts.ReplaceAttr
	if rep != nil && attr.Value.Kind() != slog.KindGroup {
		attr = rep(groups, attr)
		attr.Value, color = h.resolve(attr.Value, color)
	}

	if attr.Equal(slog.Attr{}) {
		return
	}

	if attr.Value.Kind() == slog.KindGroup {
		if attr.Key != "" {
			prefix += attr.Key + "."
			if rep != nil {
				groups = append(groups, attr.Key)
			}
		}
		for _, groupAttr := range attr.Value.Group() {
			h.appendAttr(buf, groupAttr, prefix, groups, color)
		}
		return
	}

	if h.opts.NoColor {
		h.appendKey(buf, attr.Key, prefix)
		h.appendValue(buf, attr.Value, true)
	} else {
		if color >= 0 {
			appendSGR(buf, uint8(color), true)
			h.appendKey(buf, attr.Key, prefix)
			buf.writeString(ansiResetFaint)
			h.appendValue(buf, attr.Value, true)
			buf.writeString(ansiReset)
		} else {
			buf.writeString(ansiFaint)
			h.appendKey(buf, attr.Key, prefix)
			buf.writeString(ansiReset)
			h.appendValue(buf, attr.Value, true)
		}
	}
	buf.writeByte(' ')
}

func (h *textHandler) appendKey(buf *buffer, key, prefix string) {
	defer buf.writeByte('=')

	color := !h.opts.NoColor
	switch {
	case prefix == "":
		appendString(buf, key, true, color)
		return
	case color:
		if shouldQuoting(prefix) || shouldQuoting(key) {
			// prefix must end with '.'
			appendQuotedString(buf, prefix)
			i := len(*buf) - 2
			*buf = (*buf)[:i]
			appendQuotedString(buf, key)
			(*buf)[i] = '.'
			return
		}
	default:
		var prefixEsc, keyEsc bool
		prefix, prefixEsc = stripSGR(prefix)
		key, keyEsc = stripSGR(key)
		if prefixEsc || keyEsc || needsQuoting(prefix) || needsQuoting(key) {
			// prefix must end with '.'
			*buf = strconv.AppendQuote(*buf, prefix)
			i := len(*buf) - 2
			*buf = strconv.AppendQuote((*buf)[:i], key)
			(*buf)[i] = '.'
			return
		}
	}
	buf.writeString(prefix)
	buf.writeString(key)
}

func (h *textHandler) appendValue(buf *buffer, v slog.Value, quote bool) {
	switch v.Kind() {
	case slog.KindString:
		appendString(buf, v.String(), quote, !h.opts.NoColor)
	case slog.KindInt64:
		*buf = strconv.AppendInt(*buf, v.Int64(), 10)
	case slog.KindUint64:
		*buf = strconv.AppendUint(*buf, v.Uint64(), 10)
	case slog.KindFloat64:
		*buf = strconv.AppendFloat(*buf, v.Float64(), 'g', -1, 64)
	case slog.KindBool:
		*buf = strconv.AppendBool(*buf, v.Bool())
	case slog.KindDuration:
		appendString(buf, v.Duration().String(), quote, !h.opts.NoColor)
	case slog.KindTime:
		*buf = appendRFC3339Millis(*buf, v.Time())
	case slog.KindAny:
		defer func() {
			// Copied from log/slog/handler.go.
			if r := recover(); r != nil {
				// If it panics with a nil pointer, the most likely cases are
				// an encoding.TextMarshaler or error fails to guard against nil,
				// in which case "<nil>" seems to be the feasible choice.
				//
				// Adapted from the code in fmt/print.go.
				if v := reflect.ValueOf(v.Any()); v.Kind() == reflect.Pointer && v.IsNil() {
					buf.writeString("<nil>")
					return
				}

				// Otherwise just print the original panic message.
				appendString(buf, fmt.Sprintf("!PANIC: %v", r), true, !h.opts.NoColor)
			}
		}()

		switch cv := v.Any().(type) {
		case encoding.TextMarshaler:
			data, err := cv.MarshalText()
			if err != nil {
				appendString(buf, fmt.Sprintf("!ERROR:%v", err), quote, !h.opts.NoColor)
				break
			}
			appendString(buf, string(data), quote, !h.opts.NoColor)
		case *slog.Source:
			switch cv {
			case nil:
				buf.writeString("<nil>")
			default:
				appendSource(buf, cv.File, cv.Line)
			}
		default:
			if bs, ok := byteSlice(cv); ok {
				if quote {
					*buf = strconv.AppendQuote(*buf, string(bs))
				} else {
					buf.write(bs)
				}
				break
			}
			appendString(buf, fmt.Sprintf("%+v", cv), quote, !h.opts.NoColor)
		}
	}
}

// byteSlice returns its argument as a []byte if the argument's
// underlying type is []byte, along with a second return value of true.
// Otherwise it returns nil, false.
//
// Copied from log/slog/text_handler.go.
func byteSlice(a any) ([]byte, bool) {
	if bs, ok := a.([]byte); ok {
		return bs, true
	}
	// Like Printf's %s, we allow both the slice type and the byte element type to be named.
	t := reflect.TypeOf(a)
	if t != nil && t.Kind() == reflect.Slice && t.Elem().Kind() == reflect.Uint8 {
		return reflect.ValueOf(a).Bytes(), true
	}
	return nil, false
}

func (h *textHandler) appendTintValue(buf *buffer, val slog.Value, quote bool, color int16, faint bool) {
	if h.opts.NoColor {
		h.appendValue(buf, val, quote)
	} else {
		if color >= 0 {
			appendSGR(buf, uint8(color), faint)
		} else if faint {
			buf.writeString(ansiFaint)
		}
		h.appendValue(buf, val, quote)
		if color >= 0 || faint {
			buf.writeString(ansiReset)
		}
	}
}

// Copied from log/slog/handler.go.
func appendRFC3339Millis(b []byte, t time.Time) []byte {
	// Format according to time.RFC3339Nano since it is highly optimized,
	// but truncate it to use millisecond resolution.
	// Unfortunately, that format trims trailing 0s, so add 1/10 millisecond
	// to guarantee that there are exactly 4 digits after the period.
	const prefixLen = len("2006-01-02T15:04:05.000")
	n := len(b)
	t = t.Truncate(time.Millisecond).Add(time.Millisecond / 10)
	b = t.AppendFormat(b, time.RFC3339Nano)
	b = append(b[:n+prefixLen], b[n+prefixLen+1:]...) // drop the 4th digit
	return b
}

func appendSGR(buf *buffer, color uint8, faint bool) {
	buf.writeString("\u001b[")
	if faint {
		buf.writeString("2;")
	}
	switch {
	case color < 8:
		*buf = strconv.AppendUint(*buf, uint64(color)+30, 10)
	case color < 16:
		*buf = strconv.AppendUint(*buf, uint64(color)+82, 10)
	default:
		buf.writeString("38;5;")
		*buf = strconv.AppendUint(*buf, uint64(color), 10)
	}
	buf.writeByte('m')
}

func appendString(buf *buffer, s string, quote, color bool) {
	if !quote {
		buf.writeString(s)
		return
	}

	if color {
		quote = shouldQuoting(s)
	} else {
		s, quote = stripSGR(s)
		quote = quote || needsQuoting(s)
	}

	switch {
	case !quote:
		buf.writeString(s)
	case color:
		appendQuotedString(buf, s)
	default:
		*buf = strconv.AppendQuote(*buf, s)
	}
}

// func appendQuotedString(buf *buffer, s string) {
// 	var stack [128]byte
// 	q := stack[:0]
// 	buf.writeByte('"')
// 	var i, k int
// 	for {
// 		j := strings.IndexByte(s[k:], ansiEsc)
// 		if j < 0 {
// 			q = strconv.AppendQuote(q[:0], s[i:])
// 			buf.write(q[1:])
// 			break
// 		}
// 		j += k
// 		if k = indexSGREnd(s, j); k < 0 {
// 			k = j + 1
// 			continue
// 		}
// 		q = strconv.AppendQuote(q[:0], s[i:j])
// 		buf.write(q[1 : len(q)-1])
// 		buf.writeString(s[j:k])
// 		i = k
// 	}
// }

func appendQuotedString(buf *buffer, s string) {
	n := len(*buf)
	*buf = strconv.AppendQuote(*buf, s)
	n++
	*buf = (*buf)[:n+unescapeSGR((*buf)[n:])]
}

func unescapeSGR(b []byte) int {
	l := len(b)
	j := bytes.IndexByte(b, '\\')
	if j < 0 {
		return l
	}

	i, w := j, j
	for {
		k := indexEscapedSGREnd(b, j)
		if k < 0 {
			k = j + 1
			if k < l && b[k] == '\\' {
				k++
			}
		} else {
			w += copy(b[w:], b[i:j])
			b[w] = ansiEsc
			w++
			i = j + 4 // len(esc)
			w += copy(b[w:], b[i:k])
			i = k
		}
		j = bytes.IndexByte(b[k:], '\\')
		if j < 0 {
			w += copy(b[w:], b[i:])
			return w
		}
		j += k
	}
}

func indexEscapedSGREnd(b []byte, i int) int {
	l := len(b)
	i++
	if i+4 > l || b[i] != 'x' || b[i+1] != '1' || b[i+2] != 'b' || b[i+3] != '[' {
		return -1
	}
	i += 4
	for i < l && b[i] >= 0x30 && b[i] <= 0x3B {
		i++
	}
	if i < l && b[i] == 'm' {
		return i + 1
	}
	return -1
}

func stripSGR(s string) (string, bool) {
	j := strings.IndexByte(s, ansiEsc)
	if j < 0 {
		return s, false
	}

	var escRemains bool
	var buf strings.Builder
	l := len(s)
	buf.Grow(l)

	var i int
	for {
		k := indexSGREnd(s, j)
		if k < 0 {
			escRemains = true
			k = j + 1
		} else {
			buf.WriteString(s[i:j])
			i = k
		}
		j = strings.IndexByte(s[k:], ansiEsc)
		if j < 0 {
			buf.WriteString(s[i:])
			break
		}
		j += k
	}

	if buf.Len() == l {
		return s, escRemains
	}
	return buf.String(), escRemains
}

func shouldQuoting(s string) bool {
	l := len(s)
	if l == 0 {
		return true
	}
	j := strings.IndexByte(s, ansiEsc)
	if j < 0 {
		return needsQuoting(s)
	}

	var visible bool
	var i int
	for {
		if i != j {
			visible = true
			if needsQuoting(s[i:j]) {
				return true
			}
		}
		k := indexSGREnd(s, j)
		if k < 0 {
			return true
		}
		if i = k; i >= l {
			return !visible
		}
		j = strings.IndexByte(s[i:], ansiEsc)
		if j < 0 {
			return needsQuoting(s[i:])
		}
		j += i
	}
}

func indexSGREnd(s string, esc int) int {
	l := len(s)
	i := esc + 1
	if i >= l || s[i] != '[' {
		return -1
	}
	i++
	for i < l && s[i] >= 0x30 && s[i] <= 0x3B {
		i++
	}
	if i < l && s[i] == 'm' {
		return i + 1
	}
	return -1
}

// Modified from log/slog/text_handler.go.
func needsQuoting(s string) bool {
	l := len(s)
	if l == 0 {
		return true
	}
	for i := 0; i < l; {
		b := s[i]
		if b < utf8.RuneSelf {
			// Quote anything except a backslash that would need quoting in a
			// JSON string, as well as space and '='
			if b != '\\' && (b == ' ' || b == '=' || !safeSet[b]) {
				return true
			}
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError || unicode.IsSpace(r) || !unicode.IsPrint(r) {
			return true
		}
		i += size
	}
	return false
}

// Copied from encoding/json/tables.go.
var safeSet = [utf8.RuneSelf]bool{
	' ':      true,
	'!':      true,
	'"':      false,
	'#':      true,
	'$':      true,
	'%':      true,
	'&':      true,
	'\'':     true,
	'(':      true,
	')':      true,
	'*':      true,
	'+':      true,
	',':      true,
	'-':      true,
	'.':      true,
	'/':      true,
	'0':      true,
	'1':      true,
	'2':      true,
	'3':      true,
	'4':      true,
	'5':      true,
	'6':      true,
	'7':      true,
	'8':      true,
	'9':      true,
	':':      true,
	';':      true,
	'<':      true,
	'=':      true,
	'>':      true,
	'?':      true,
	'@':      true,
	'A':      true,
	'B':      true,
	'C':      true,
	'D':      true,
	'E':      true,
	'F':      true,
	'G':      true,
	'H':      true,
	'I':      true,
	'J':      true,
	'K':      true,
	'L':      true,
	'M':      true,
	'N':      true,
	'O':      true,
	'P':      true,
	'Q':      true,
	'R':      true,
	'S':      true,
	'T':      true,
	'U':      true,
	'V':      true,
	'W':      true,
	'X':      true,
	'Y':      true,
	'Z':      true,
	'[':      true,
	'\\':     false,
	']':      true,
	'^':      true,
	'_':      true,
	'`':      true,
	'a':      true,
	'b':      true,
	'c':      true,
	'd':      true,
	'e':      true,
	'f':      true,
	'g':      true,
	'h':      true,
	'i':      true,
	'j':      true,
	'k':      true,
	'l':      true,
	'm':      true,
	'n':      true,
	'o':      true,
	'p':      true,
	'q':      true,
	'r':      true,
	's':      true,
	't':      true,
	'u':      true,
	'v':      true,
	'w':      true,
	'x':      true,
	'y':      true,
	'z':      true,
	'{':      true,
	'|':      true,
	'}':      true,
	'~':      true,
	'\u007f': true,
}

type tintValue struct {
	slog.Value
	Color uint8
}

// LogValue implements the [slog.LogValuer] interface.
func (v tintValue) LogValue() slog.Value {
	return v.Value
}

// Err returns a tinted (colorized) [slog.Attr] that will be written in red color.
// When used with any other [slog.Handler], it behaves as
//
//	slog.Any("err", err)
func Err(err error) slog.Attr {
	return Attr(9, slog.Any(errKey, err))
}

// Attr returns a tinted (colorized) [slog.Attr] that will be written in the
// specified color. When used with any other [slog.Handler], it behaves as a
// plain [slog.Attr].
//
// Use the uint8 color value to specify the color of the attribute:
//
//   - 0-7: standard ANSI colors
//   - 8-15: high intensity ANSI colors
//   - 16-231: 216 colors (6×6×6 cube)
//   - 232-255: grayscale from dark to light in 24 steps
//
// See https://en.wikipedia.org/wiki/ANSI_escape_code#8-bit
func Attr(color uint8, attr slog.Attr) slog.Attr {
	attr.Value = slog.AnyValue(tintValue{attr.Value, color})
	return attr
}
