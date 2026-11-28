package main

import (
	"encoding/json"
	"encoding/json/jsontext"
	jsonv2 "encoding/json/v2"
	"fmt"
	"io"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// A single attribute-level diff line inside an expanded resource node.
// Attribute lines carry key/old/new so the view can colour and align them;
// free-form lines (notices) use text alone.
type diffLine struct {
	sym      byte // '+', '-', '~'
	key      string
	old, new string
	text     string
	forces   bool // attribute forces replacement
}

const maxDiffValueLen = 100
const maxDiffLines = 400

// Value paths. Each step is introduced by a control character that cannot
// occur in a real key, so keys containing "." or "[" (kubernetes labels like
// "app.kubernetes.io/name") can't be mistaken for nesting. display() turns a
// path into the usual a.b[0].c form.
const (
	keyStep = "\x1f" // a map key / object attribute follows
	idxStep = "\x1e" // a list index follows
)

func joinPath(prefix, key string) string  { return prefix + keyStep + key }
func idxPath(prefix string, i int) string { return prefix + idxStep + strconv.Itoa(i) }

var idxRe = regexp.MustCompile(idxStep + "([0-9]+)")

func display(p string) string {
	p = idxRe.ReplaceAllString(p, "[$1]")
	return oneLine(strings.TrimPrefix(strings.ReplaceAll(p, keyStep, "."), "."))
}

// flatten walks an arbitrary decoded-JSON value, producing leaf paths.
func flatten(prefix string, v any, out map[string]any) {
	switch t := v.(type) {
	case map[string]any:
		if len(t) == 0 {
			out[prefix] = t
			return
		}
		for k, vv := range t {
			flatten(joinPath(prefix, k), vv, out)
		}
	case []any:
		if len(t) == 0 {
			out[prefix] = t
			return
		}
		for i, vv := range t {
			flatten(idxPath(prefix, i), vv, out)
		}
	default:
		out[prefix] = v
	}
}

// subtrees records every value in v, containers included, under the same
// paths flatten uses, so a collapsed collection can be rendered by lookup.
func subtrees(prefix string, v any, out map[string]any) {
	out[prefix] = v
	switch t := v.(type) {
	case map[string]any:
		for k, vv := range t {
			subtrees(joinPath(prefix, k), vv, out)
		}
	case []any:
		for i, vv := range t {
			subtrees(idxPath(prefix, i), vv, out)
		}
	}
}

// parentPath drops the last path step (a top-level key's parent is the root "").
func parentPath(p string) (string, bool) {
	i := strings.LastIndexAny(p, keyStep+idxStep)
	if i < 0 {
		return "", false
	}
	return p[:i], true
}

// marked reports whether path, or any container above it, is flagged.
// terraform flags a whole sensitive or unknown collection once, at the
// collection itself, not on each element inside it.
func marked(set map[string]bool, path string) bool {
	if len(set) == 0 {
		return false
	}
	for p, ok := path, true; ok; p, ok = parentPath(p) {
		if set[p] {
			return true
		}
	}
	return false
}

// anyUnder reports whether path itself or anything inside it is flagged.
func anyUnder(set map[string]bool, path string) bool {
	for p := range set {
		if p == path || strings.HasPrefix(p, path+keyStep) || strings.HasPrefix(p, path+idxStep) {
			return true
		}
	}
	return false
}

// truePaths collects paths whose leaf value is `true` (used for
// after_unknown and *_sensitive structures).
func truePaths(v any) map[string]bool {
	flat := map[string]any{}
	flatten("", v, flat)
	out := map[string]bool{}
	for k, vv := range flat {
		if b, ok := vv.(bool); ok && b {
			out[k] = true
		}
	}
	return out
}

// renderVal prints a value as compact JSON, without HTML escaping (so & < >
// stay readable) and cut on rune boundaries.
func renderVal(v any) string {
	return truncRunes(renderFull(v), maxDiffValueLen)
}

// valJSON is encoding/json without HTML escaping, the same as an Encoder
// after SetEscapeHTML(false), but built once instead of per value.
var valJSON = jsonv2.JoinOptions(json.DefaultOptionsV1(), jsontext.EscapeForHTML(false))

// renderFull is renderVal without the length cut.
func renderFull(v any) string {
	if v == nil {
		return "null"
	}
	b, err := jsonv2.Marshal(v, valJSON)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	return clean(string(b))
}

// diffContext is how much unchanged text stays in front of the first
// difference when focus has to cut the start off a value.
const diffContext = 12

// focus keeps the first difference between an old and a new value visible
// when they are cut to wo and wn runes: if it would fall past the cut, both
// lose their shared start (bar a little context) to "…". Without this, two
// long values that differ near the end print the same.
func focus(o, n string, wo, wn int) (string, string) {
	if o == n { // no difference to show, e.g. "(sensitive)" on both sides
		return o, n
	}
	or, nr := []rune(o), []rune(n)
	i := 0
	for i < len(or) && i < len(nr) && or[i] == nr[i] {
		i++
	}
	hidden := func(r []rune, w int) bool { return len(r) > w && i+4 > w-1 }
	if !hidden(or, wo) && !hidden(nr, wn) {
		return o, n
	}
	cut := i - min(diffContext, min(wo, wn)/3)
	if cut <= 1 {
		return o, n
	}
	return "…" + string(or[cut:]), "…" + string(nr[cut:])
}

// renderChanged renders both sides of a changed value, cut like renderVal
// but focused on where they differ.
func renderChanged(b, a any) (string, string) {
	o, n := focus(renderFull(b), renderFull(a), maxDiffValueLen, maxDiffValueLen)
	return truncRunes(o, maxDiffValueLen), truncRunes(n, maxDiffValueLen)
}

// jsonDoc decodes s when it holds a JSON object or array, the test
// terraform's own renderer uses to show jsonencode() values (IAM policies,
// container definitions) as a structure. Numbers stay as written.
func jsonDoc(s string) (any, bool) {
	if !strings.HasPrefix(s, "{") && !strings.HasPrefix(s, "[") {
		return nil, false
	}
	d := json.NewDecoder(strings.NewReader(s))
	d.UseNumber()
	var v any
	if d.Decode(&v) != nil {
		return nil, false
	}
	if _, err := d.Token(); err != io.EOF { // trailing data: not one document
		return nil, false
	}
	return v, true
}

// textDiff expands a string attribute that holds a JSON document or several
// lines of text into lines for what changed inside it, as terraform shows
// jsonencode() values and heredocs. A missing or null side counts as empty.
// ok is false for any other value, which the caller prints whole.
func textDiff(path string, b, a any, hasB, hasA bool) (lines []diffLine, ok bool) {
	bs, bStr := b.(string)
	as, aStr := a.(string)
	bNone, aNone := !hasB || b == nil, !hasA || a == nil
	if (!bStr && !bNone) || (!aStr && !aNone) || (bNone && aNone) {
		return nil, false
	}
	bDoc, bJSON := jsonDoc(bs)
	aDoc, aJSON := jsonDoc(as)
	switch {
	case (bJSON || bNone) && (aJSON || aNone):
		before, after := map[string]any{}, map[string]any{}
		if bJSON {
			flatten(path, bDoc, before)
		}
		if aJSON {
			flatten(path, aDoc, after)
		}
		lines = leafDiff(before, after)
		if len(lines) == 0 && bs != as {
			lines = []diffLine{{sym: '~', text: display(path) + ": only whitespace changed"}}
		}
		return lines, true
	case !bJSON && !aJSON && (strings.Contains(bs, "\n") || strings.Contains(as, "\n")):
		return lineDiff(display(path), bs, as, bNone, aNone), true
	}
	return nil, false
}

// leafDiff compares two flattened values that hold no unknown or sensitive
// parts.
func leafDiff(before, after map[string]any) []diffLine {
	keys := make([]string, 0, len(before)+len(after))
	for k := range before {
		keys = append(keys, k)
	}
	for k := range after {
		if _, ok := before[k]; !ok {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	var lines []diffLine
	for _, k := range keys {
		b, hasB := before[k]
		a, hasA := after[k]
		switch {
		case hasB && hasA:
			if !reflect.DeepEqual(a, b) {
				o, n := renderChanged(b, a)
				lines = append(lines, diffLine{sym: '~', key: display(k), old: o, new: n})
			}
		case hasA:
			lines = append(lines, diffLine{sym: '+', key: display(k), new: renderVal(a)})
		default:
			lines = append(lines, diffLine{sym: '-', key: display(k), old: renderVal(b)})
		}
	}
	return lines
}

// maxLineCells bounds the line-alignment table (old × new lines) in
// lineEdits; past it the differing middle is shown as all changed.
const maxLineCells = 1 << 20

// lineDiff lists the lines that changed in a multi-line text, numbered as in
// the new text (the old one for removed lines), unchanged lines left out.
func lineDiff(key, bs, as string, bNone, aNone bool) []diffLine {
	split := func(s string, none bool) []string {
		if none {
			return nil
		}
		return strings.Split(strings.TrimSuffix(s, "\n"), "\n")
	}
	ol, nl := split(bs, bNone), split(as, aNone)
	var lines []diffLine
	for _, e := range lineEdits(ol, nl) {
		switch {
		case e.old < 0:
			lines = append(lines, diffLine{sym: '+', key: fmt.Sprintf("%s line %d", key, e.new+1), new: renderVal(nl[e.new])})
		case e.new < 0:
			lines = append(lines, diffLine{sym: '-', key: fmt.Sprintf("%s line %d", key, e.old+1), old: renderVal(ol[e.old])})
		default:
			o, n := renderChanged(ol[e.old], nl[e.new])
			lines = append(lines, diffLine{sym: '~', key: fmt.Sprintf("%s line %d", key, e.new+1), old: o, new: n})
		}
	}
	if len(lines) == 0 && bs != as {
		lines = []diffLine{{sym: '~', text: key + ": only whitespace changed"}}
	}
	return lines
}

// lineEdit is one changed line: removed (new < 0), added (old < 0) or
// rewritten (both set). Fields index the old and new lines.
type lineEdit struct{ old, new int }

// lineEdits aligns two texts line by line (longest common subsequence after
// trimming the shared start and end) and returns the edits in order. Within
// a run of changes, removed and added lines pair up as rewrites.
func lineEdits(ol, nl []string) []lineEdit {
	p := 0
	for p < len(ol) && p < len(nl) && ol[p] == nl[p] {
		p++
	}
	s := 0
	for s < len(ol)-p && s < len(nl)-p && ol[len(ol)-1-s] == nl[len(nl)-1-s] {
		s++
	}
	om, nm := ol[p:len(ol)-s], nl[p:len(nl)-s]
	n, m := len(om), len(nm)

	var out []lineEdit
	var dels, adds []int
	flush := func() {
		k := 0
		for ; k < len(dels) && k < len(adds); k++ {
			out = append(out, lineEdit{dels[k], adds[k]})
		}
		for _, i := range dels[k:] {
			out = append(out, lineEdit{i, -1})
		}
		for _, j := range adds[k:] {
			out = append(out, lineEdit{-1, j})
		}
		dels, adds = dels[:0], adds[:0]
	}
	if n*m > maxLineCells {
		for i := range n {
			dels = append(dels, p+i)
		}
		for j := range m {
			adds = append(adds, p+j)
		}
		flush()
		return out
	}
	// lcs[i*(m+1)+j] is the longest common subsequence of om[i:] and nm[j:]
	lcs := make([]int32, (n+1)*(m+1))
	at := func(i, j int) int32 { return lcs[i*(m+1)+j] }
	for i := n - 1; i >= 0; i-- {
		for j := m - 1; j >= 0; j-- {
			if om[i] == nm[j] {
				lcs[i*(m+1)+j] = at(i+1, j+1) + 1
			} else {
				lcs[i*(m+1)+j] = max(at(i+1, j), at(i, j+1))
			}
		}
	}
	for i, j := 0, 0; i < n || j < m; {
		switch {
		case i < n && j < m && om[i] == nm[j]:
			flush()
			i, j = i+1, j+1
		case j < m && (i == n || at(i, j+1) >= at(i+1, j)):
			adds = append(adds, p+j)
			j++
		default:
			dels = append(dels, p+i)
			i++
		}
	}
	flush()
	return out
}

// replacePathPrefixes converts terraform's replace_paths (a list of steps:
// strings are keys, numbers are indexes) to our path form.
func replacePathPrefixes(rps [][]any) []string {
	var out []string
	for _, rp := range rps {
		p := ""
		for _, step := range rp {
			switch s := step.(type) {
			case string:
				p = joinPath(p, s)
			case float64:
				p = idxPath(p, int(s))
			}
		}
		out = append(out, p)
	}
	return out
}

// diffResource computes attribute-level diff lines for a resource change.
func diffResource(ch *ChangeRepr) []diffLine {
	before := map[string]any{}
	after := map[string]any{}
	flatten("", ch.Before, before)
	flatten("", ch.After, after)
	beforeAll := map[string]any{}
	subtrees("", ch.Before, beforeAll)
	unknown := truePaths(ch.AfterUnknown)
	sensB := truePaths(ch.BeforeSensitive)
	sensA := truePaths(ch.AfterSensitive)
	forces := replacePathPrefixes(ch.ReplacePaths)

	keySet := map[string]bool{}
	for k := range before {
		keySet[k] = true
	}
	for k := range after {
		keySet[k] = true
	}
	for k := range unknown {
		keySet[k] = true
	}
	keys := make([]string, 0, len(keySet))
	for k := range keySet {
		if k != "" {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)

	forcesRepl := func(path string) bool {
		for _, p := range forces {
			if p != "" && (path == p || strings.HasPrefix(path, p+keyStep) || strings.HasPrefix(path, p+idxStep)) {
				return true
			}
		}
		return false
	}

	var lines []diffLine
	for _, k := range keys {
		if len(lines) >= maxDiffLines {
			lines = append(lines, diffLine{sym: '~', text: "… (diff truncated)"})
			break
		}
		// inside a collection that became unknown: reported once, at the collection
		if par, ok := parentPath(k); ok && marked(unknown, par) {
			continue
		}
		b, hasB := before[k]
		a, hasA := after[k]
		unk := unknown[k]
		hidden := false // old value contains something sensitive
		if !hasB && unk {
			// a whole object/list that existed before is now unknown
			if sub, ok := beforeAll[k]; ok {
				b, hasB = sub, true
				hidden = anyUnder(sensB, k)
			}
		}

		sB, sA := hidden || marked(sensB, k), marked(sensA, k)
		// only fully known, non-sensitive values are looked into: comparing
		// would otherwise reveal how a secret relates to the other side
		if !unk && !sB && !sA {
			if sub, ok := textDiff(k, b, a, hasB, hasA); ok {
				f := forcesRepl(k)
				for i := range sub {
					sub[i].forces = f
					if f && sub[i].key == "" {
						sub[i].text += "  # forces replacement"
					}
				}
				lines = append(lines, sub...)
				if len(lines) > maxDiffLines {
					lines = append(lines[:maxDiffLines], diffLine{sym: '~', text: "… (diff truncated)"})
					break
				}
				continue
			}
		}

		oldStr := renderVal(b)
		newStr := renderVal(a)
		if hasB && hasA && !unk && !sB && !sA {
			oldStr, newStr = renderChanged(b, a)
		}
		if sB {
			oldStr = "(sensitive)"
		}
		if sA {
			newStr = "(sensitive)"
		}
		if unk {
			newStr = "(known after apply)"
		}

		switch {
		case hasB && (hasA || unk):
			if !unk && reflect.DeepEqual(a, b) {
				continue // unchanged
			}
			lines = append(lines, diffLine{sym: '~', key: display(k), old: oldStr, new: newStr, forces: forcesRepl(k)})
		case !hasB && (hasA || unk):
			lines = append(lines, diffLine{sym: '+', key: display(k), new: newStr})
		case hasB:
			lines = append(lines, diffLine{sym: '-', key: display(k), old: oldStr})
		}
	}
	return lines
}
