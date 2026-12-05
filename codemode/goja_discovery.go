package codemode

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"

	"github.com/dailz1/go-agent/internal/bm25"
	"github.com/dop251/goja"
)

// RunGuestWithDiscovery prepares the guest catalog and index under the run's
// supervision before starting the interpreter.
func (g *GojaExecutor) RunGuestWithDiscovery(ctx context.Context, req RunRequest, corpus []string) (RunOutcome, error) {
	stop := req.Control.StopRequested
	if stop() {
		return RunOutcome{}, nil
	}
	if len(corpus) != len(req.Tools) {
		return RunOutcome{}, fmt.Errorf("discovery corpus has %d entries for %d tools", len(corpus), len(req.Tools))
	}
	catalog, _, err := renderDiscovery(g, req.Tools, stop)
	if stop() {
		return RunOutcome{}, nil
	}
	if err != nil {
		return RunOutcome{}, err
	}
	docs := make([]bm25.Document, len(corpus))
	for i, text := range corpus {
		if stop() {
			return RunOutcome{}, nil
		}
		docs[i] = bm25.Document{Name: req.Tools[i].Name, Text: text}
	}
	idx, stopped := bm25.New(docs, stop)
	if stopped {
		return RunOutcome{}, nil
	}
	return g.RunWithDiscovery(ctx, req, catalog, rankDiscovery(idx, catalog, stop))
}

type gojaDiscoveryTool struct {
	name, preview, description, declaration goja.Value
	notes                                   []goja.Value
}

func putDiscoveryProperty(obj *goja.Object, key string, value goja.Value) {
	if err := obj.DefineDataProperty(key, value, goja.FLAG_TRUE, goja.FLAG_TRUE, goja.FLAG_TRUE); err != nil {
		panic(err)
	}
}

func (vm *gojaVM) installDiscovery(global *goja.Object, catalog []DiscoveryTool, rank DiscoveryRank) bool {
	rt := vm.rt
	byName := make(map[string]int, len(catalog))
	entries := make([]gojaDiscoveryTool, len(catalog))
	for i, t := range catalog {
		if vm.req.Control.StopRequested() {
			return false
		}
		byName[t.Name] = i
		item := gojaDiscoveryTool{
			name: rt.ToValue(t.Name), preview: rt.ToValue(t.DescriptionPreview),
			description: rt.ToValue(t.Description), declaration: rt.ToValue(t.Declaration),
			notes: make([]goja.Value, len(t.Notes)),
		}
		for j, note := range t.Notes {
			item.notes[j] = rt.ToValue(note)
		}
		entries[i] = item
	}

	throw := func(kind FailureKind, message string) {
		err := rt.NewObject()
		putDiscoveryProperty(err, "kind", rt.ToValue(string(kind)))
		putDiscoveryProperty(err, "message", rt.ToValue(message))
		panic(goja.Value(err))
	}
	invalid := func(message string) { throw(FailureArgsInvalid, message) }

	list := func(call goja.FunctionCall) goja.Value {
		offset, offsetOK := discoveryInteger(call.Argument(0), 0, 0)
		limit, limitOK := discoveryInteger(call.Argument(1), 16, 1)
		if len(call.Arguments) > 2 || !offsetOK || !limitOK || limit > 32 {
			invalid("listTools requires a non-negative safe integer offset and an integer limit from 1 to 32")
		}
		items := rt.NewArray()
		next := goja.Null()
		if offset < float64(len(entries)) {
			start := int(offset)
			end := start + min(len(entries)-start, int(limit))
			for i, entry := range entries[start:end] {
				item := rt.NewObject()
				putDiscoveryProperty(item, "name", entry.name)
				putDiscoveryProperty(item, "descriptionPreview", entry.preview)
				putDiscoveryProperty(items, strconv.Itoa(i), item)
			}
			if end < len(entries) {
				next = rt.ToValue(end)
			}
		}
		page := rt.NewObject()
		putDiscoveryProperty(page, "items", items)
		putDiscoveryProperty(page, "nextOffset", next)
		return page
	}

	describe := func(call goja.FunctionCall) goja.Value {
		name, ok := call.Argument(0).(goja.String)
		if len(call.Arguments) != 1 || !ok {
			invalid("describeTool requires exactly one string name")
		}
		if isConcatString(name) {
			invalid("describeTool requires a plain string name; concatenated strings are rejected, write the name as one string literal")
		}
		i, found := byName[name.String()]
		if !found || !entries[i].name.SameAs(name) {
			throw(FailureNotFound, "tool is not exposed to this execution")
		}
		entry := entries[i]
		notes := rt.NewArray()
		for j, note := range entry.notes {
			putDiscoveryProperty(notes, strconv.Itoa(j), note)
		}
		detail := rt.NewObject()
		putDiscoveryProperty(detail, "name", entry.name)
		putDiscoveryProperty(detail, "description", entry.description)
		putDiscoveryProperty(detail, "declaration", entry.declaration)
		putDiscoveryProperty(detail, "notes", notes)
		return detail
	}

	search := func(call goja.FunctionCall) goja.Value {
		query, ok := call.Argument(0).(goja.String)
		limit, limitOK := discoveryInteger(call.Argument(1), 5, 1)
		if len(call.Arguments) > 2 || !ok || !limitOK {
			invalid("searchTools requires a string query and a positive safe integer limit")
		}
		const maxRunes = 256
		// The pinned Goja flattens a concatString on its first read, and
		// concatenating an empty operand adds a node without adding length,
		// so the cost of reading a rope is bounded by neither Length() nor
		// the 256-rune cap. Refuse every rope before touching it. Every other
		// representation keeps a streaming reader.
		if isConcatString(query) {
			invalid("searchTools requires a plain string query; concatenated strings are rejected, write the query as one string literal")
		}
		reader := query.Reader()
		var text strings.Builder
		for n := 0; ; n++ {
			r, _, err := reader.ReadRune()
			if err != nil {
				if errors.Is(err, goja.InvalidRuneError) {
					invalid("searchTools query contains an unpaired surrogate")
				}
				break
			}
			if n == maxRunes {
				invalid("searchTools query exceeds 256 runes")
			}
			text.WriteRune(r)
		}
		matches, failure, stopped := rank(text.String(), int(min(limit, 100)))
		if stopped {
			rt.Interrupt(&gojaInterrupt{})
			return goja.Undefined()
		}
		if failure != nil {
			throw(failure.Kind, failure.Message)
		}
		items := rt.NewArray()
		for i, match := range matches {
			entry := entries[byName[match.Name]]
			item := rt.NewObject()
			putDiscoveryProperty(item, "name", entry.name)
			putDiscoveryProperty(item, "description", entry.description)
			putDiscoveryProperty(items, strconv.Itoa(i), item)
		}
		return items
	}
	putDiscoveryProperty(global, "listTools", rt.ToValue(list))
	putDiscoveryProperty(global, "describeTool", rt.ToValue(describe))
	putDiscoveryProperty(global, "searchTools", rt.ToValue(search))
	return true
}

// isConcatString reports whether v is Goja's lazy concatenation rope. It
// inspects only the value's type; a rope is never read on the discovery path.
func isConcatString(v goja.String) bool {
	typ := reflect.TypeOf(v)
	return typ.Kind() == reflect.Pointer && typ.Elem().Name() == "concatString" &&
		typ.Elem().PkgPath() == "github.com/dop251/goja"
}

func discoveryInteger(v goja.Value, fallback, minimum float64) (float64, bool) {
	if goja.IsUndefined(v) {
		return fallback, true
	}
	if !goja.IsNumber(v) {
		return 0, false
	}
	n := v.ToFloat()
	return n, n >= minimum && n <= 1<<53-1 && math.Trunc(n) == n
}
