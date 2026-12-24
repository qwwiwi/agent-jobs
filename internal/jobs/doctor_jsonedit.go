package jobs

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
)

// Editing a JSON file someone else owns (doctor --fix): the file is parsed into nodes that remember
// their byte ranges, and a removal cuts those ranges out of the original bytes. Everything that is not
// removed stays byte for byte: key order, indentation, unknown keys, number spelling.

// jsonNode is a JSON value with its place in the source.
type jsonNode struct {
	kind byte // '{', '[', '"' or 0 (number, true, false, null)
	// start and end bound the value; from is where its entry starts: the key for an object member,
	// start otherwise.
	start, end, from int
	keys             []string // object: the member names, in order
	kids             []*jsonNode
	str              string // string: the decoded value
	parent           *jsonNode
}

// errJSONDuplicateKey is parseJSONNodes' error for an object that has a name twice.
var errJSONDuplicateKey = errors.New("a key appears twice in one object")

// parseJSONNodes parses src (which must be valid JSON: json.Valid) into nodes.
func parseJSONNodes(src []byte) (*jsonNode, error) {
	if !json.Valid(src) {
		return nil, errors.New("not valid JSON")
	}
	p := &jsonParser{src: src}
	n, err := p.value(nil)
	if err != nil {
		return nil, err
	}
	return n, nil
}

type jsonParser struct {
	src []byte
	pos int
}

func (p *jsonParser) space() {
	for p.pos < len(p.src) {
		switch p.src[p.pos] {
		case ' ', '\t', '\n', '\r':
			p.pos++
		default:
			return
		}
	}
}

// stringEnd returns the position after the string that starts at p.pos.
func (p *jsonParser) stringEnd() int {
	i := p.pos + 1
	for i < len(p.src) && p.src[i] != '"' {
		if p.src[i] == '\\' {
			i++
		}
		i++
	}
	return i + 1
}

func (p *jsonParser) value(parent *jsonNode) (*jsonNode, error) {
	p.space()
	if p.pos >= len(p.src) {
		return nil, errors.New("not valid JSON")
	}
	n := &jsonNode{start: p.pos, from: p.pos, parent: parent}
	switch c := p.src[p.pos]; c {
	case '{', '[':
		n.kind = c
		closing := byte('}')
		if c == '[' {
			closing = ']'
		}
		p.pos++
		seen := map[string]bool{}
		for {
			p.space()
			if p.src[p.pos] == closing {
				p.pos++
				break
			}
			if p.src[p.pos] == ',' {
				p.pos++
				continue
			}
			from := p.pos
			if c == '{' {
				end := p.stringEnd()
				var key string
				if err := json.Unmarshal(p.src[p.pos:end], &key); err != nil {
					return nil, err
				}
				if seen[key] {
					return nil, fmt.Errorf("%w (%q)", errJSONDuplicateKey, key)
				}
				seen[key] = true
				n.keys = append(n.keys, key)
				p.pos = end
				p.space()
				p.pos++ // the colon
			}
			kid, err := p.value(n)
			if err != nil {
				return nil, err
			}
			kid.from = from
			n.kids = append(n.kids, kid)
		}
	case '"':
		n.kind = '"'
		end := p.stringEnd()
		if err := json.Unmarshal(p.src[p.pos:end], &n.str); err != nil {
			return nil, err
		}
		p.pos = end
	default:
		for p.pos < len(p.src) {
			switch p.src[p.pos] {
			case ',', ']', '}', ' ', '\t', '\n', '\r':
				n.end = p.pos
				return n, nil
			}
			p.pos++
		}
	}
	n.end = p.pos
	return n, nil
}

// get returns the member name of an object (nil when n is no object or has no such member).
func (n *jsonNode) get(name string) *jsonNode {
	if n == nil || n.kind != '{' {
		return nil
	}
	for i, k := range n.keys {
		if k == name {
			return n.kids[i]
		}
	}
	return nil
}

// items returns the elements of an array (nil when n is no array).
func (n *jsonNode) items() []*jsonNode {
	if n == nil || n.kind != '[' {
		return nil
	}
	return n.kids
}

// text returns a string member's value ("" when absent or no string).
func (n *jsonNode) text(name string) string {
	if v := n.get(name); v != nil && v.kind == '"' {
		return v.str
	}
	return ""
}

// cutJSONNodes returns src without the entries in gone (array elements or object members), each with
// the comma that belonged to it. A container whose every entry is gone becomes empty.
func cutJSONNodes(src []byte, root *jsonNode, gone map[*jsonNode]bool) []byte {
	type span struct{ a, b int }
	var cuts []span
	var walk func(n *jsonNode)
	walk = func(n *jsonNode) {
		kept := 0
		for _, k := range n.kids {
			if !gone[k] {
				kept++
			}
		}
		if kept == 0 && len(n.kids) > 0 {
			cuts = append(cuts, span{n.start + 1, n.end - 1})
			return
		}
		keptBefore := false
		for i, k := range n.kids {
			switch {
			case !gone[k]:
				keptBefore = true
				walk(k)
			case keptBefore:
				// The comma before it goes with it.
				cuts = append(cuts, span{n.kids[i-1].end, k.end})
			default:
				// Nothing kept before it: the comma after it goes with it.
				cuts = append(cuts, span{k.from, n.kids[i+1].from})
			}
		}
	}
	walk(root)
	sort.Slice(cuts, func(i, j int) bool { return cuts[i].a < cuts[j].a })
	out := make([]byte, 0, len(src))
	pos := 0
	for _, c := range cuts {
		if c.a < pos {
			continue
		}
		out = append(out, src[pos:c.a]...)
		pos = c.b
	}
	return append(out, src[pos:]...)
}
