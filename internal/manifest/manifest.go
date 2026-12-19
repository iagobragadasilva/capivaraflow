// Package manifest reads and writes workflows as simple YAML files, for
// `capi export/apply`, the MCP endpoint and version control.
//
//	workflow: Daily dollar rate
//	project: General
//	steps:
//	  - name: Every morning
//	    type: trigger.schedule
//	    with: { cron: "0 8 * * 1-5" }
//	  - name: Get the rate
//	    type: http.request
//	    with: { url: https://example.com/usd }
//
// Steps run in the order they are written: each one passes its result to the
// step below it. `next:` is only needed to branch, to skip ahead or to end a
// path (`next: end`). Positions on the canvas are worked out automatically,
// connections are referred to by name and secrets never appear in the file.
package manifest

import (
	"bytes"
	"errors"
	"fmt"
	"reflect"
	"sort"
	"strings"

	"go.yaml.in/yaml/v3"

	"capivaraflow/internal/domain"
	"capivaraflow/internal/nodes"
)

// Workflow is the file's top level.
type Workflow struct {
	Workflow    string `yaml:"workflow"`
	Project     string `yaml:"project,omitempty"`
	Description string `yaml:"description,omitempty"`
	// Settings are the workflow's options apart from its steps.
	Settings *Settings `yaml:"settings,omitempty"`
	Steps    []Step    `yaml:"steps"`
	Notes    []Note    `yaml:"notes,omitempty"`
}

// Settings are a workflow's options.
type Settings struct {
	// ErrorWorkflow names (or gives the id of) the workflow called when a
	// run fails; it starts at its "When a workflow fails" step.
	ErrorWorkflow string `yaml:"error_workflow,omitempty"`
}

// Step is one step of the workflow.
type Step struct {
	Name            string         `yaml:"name"`
	Type            string         `yaml:"type"`
	Connection      string         `yaml:"connection,omitempty"`
	With            map[string]any `yaml:"with,omitempty"`
	Next            *Next          `yaml:"next,omitempty"`
	Disabled        bool           `yaml:"disabled,omitempty"`
	Retry           int            `yaml:"retry,omitempty"`
	ContinueOnError bool           `yaml:"continue_on_error,omitempty"`
	Notes           string         `yaml:"notes,omitempty"`
	line            int
}

// Note is a sticky note on the canvas, optionally framing some steps.
type Note struct {
	Text   string   `yaml:"text"`
	Around []string `yaml:"around,omitempty"`
	Color  string   `yaml:"color,omitempty"`
	line   int
}

// Target is where an output goes: a step, and its input when it has several.
type Target struct {
	Step  string `yaml:"step"`
	Input string `yaml:"input,omitempty"`
}

// Next says where a step's results go. With one output it is a step name or
// a list of them; with several (a condition, a switch) it maps each output to
// step names. "end" stops the path.
type Next struct {
	End   bool
	Ports map[string][]Target // "" is the step's only output
	order []string
}

// End is the next value that stops a path.
const End = "end"

func (n *Next) UnmarshalYAML(v *yaml.Node) error {
	n.Ports = map[string][]Target{}
	switch v.Kind {
	case yaml.ScalarNode:
		if v.Value == End || v.Value == "" {
			n.End = true
			return nil
		}
		n.Ports[""] = []Target{{Step: v.Value}}
		n.order = []string{""}
		return nil
	case yaml.SequenceNode:
		t, err := targets(v)
		if err != nil {
			return err
		}
		if len(t) == 0 {
			n.End = true
		}
		n.Ports[""] = t
		n.order = []string{""}
		return nil
	case yaml.MappingNode:
		for i := 0; i+1 < len(v.Content); i += 2 {
			port := v.Content[i].Value
			t, err := targets(v.Content[i+1])
			if err != nil {
				return err
			}
			n.Ports[port] = t
			n.order = append(n.order, port)
		}
		return nil
	}
	return fmt.Errorf("line %d: next must be a step name, a list of names, or outputs mapped to names", v.Line)
}

func targets(v *yaml.Node) ([]Target, error) {
	switch v.Kind {
	case yaml.ScalarNode:
		if v.Value == End || v.Value == "" {
			return nil, nil
		}
		return []Target{{Step: v.Value}}, nil
	case yaml.MappingNode:
		var t Target
		if err := v.Decode(&t); err != nil {
			return nil, err
		}
		return []Target{t}, nil
	case yaml.SequenceNode:
		var out []Target
		for _, c := range v.Content {
			t, err := targets(c)
			if err != nil {
				return nil, err
			}
			out = append(out, t...)
		}
		return out, nil
	}
	return nil, fmt.Errorf("line %d: expected a step name", v.Line)
}

func (n Next) MarshalYAML() (any, error) {
	if n.End {
		return End, nil
	}
	enc := func(ts []Target) any {
		out := make([]any, len(ts))
		for i, t := range ts {
			if t.Input == "" {
				out[i] = t.Step
			} else {
				out[i] = t
			}
		}
		if len(out) == 1 {
			return out[0]
		}
		return out
	}
	if t, ok := n.Ports[""]; ok && len(n.Ports) == 1 {
		return enc(t), nil
	}
	m := &yaml.Node{Kind: yaml.MappingNode}
	for _, p := range n.order {
		var val yaml.Node
		if err := val.Encode(enc(n.Ports[p])); err != nil {
			return nil, err
		}
		m.Content = append(m.Content, &yaml.Node{Kind: yaml.ScalarNode, Value: p}, &val)
	}
	return m, nil
}

// Problem is one finding, with the line in the file when known.
type Problem struct {
	Line    int    `json:"line,omitempty"`
	Step    string `json:"step,omitempty"`
	Message string `json:"message"`
	Warning bool   `json:"warning,omitempty"`
}

func (p Problem) String() string {
	var b strings.Builder
	if p.Line > 0 {
		fmt.Fprintf(&b, "line %d: ", p.Line)
	}
	if p.Step != "" {
		fmt.Fprintf(&b, "step %q: ", p.Step)
	}
	b.WriteString(p.Message)
	return b.String()
}

// Errors returns the problems that are not warnings.
// Strict turns every warning into an error: with apply --strict a file
// with an unknown setting is refused instead of saved with a warning.
func Strict(probs []Problem) []Problem {
	for i := range probs {
		probs[i].Warning = false
	}
	return probs
}

func Errors(ps []Problem) []Problem {
	var out []Problem
	for _, p := range ps {
		if !p.Warning {
			out = append(out, p)
		}
	}
	return out
}

// Parse reads a manifest. Unknown fields are errors, so typos do not pass.
func Parse(data []byte) (*Workflow, []Problem) {
	var root yaml.Node
	if err := yaml.Unmarshal(data, &root); err != nil {
		return nil, []Problem{{Message: cleanYAMLError(err)}}
	}
	if len(root.Content) == 0 {
		return nil, []Problem{{Message: "the file is empty"}}
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var m Workflow
	if err := dec.Decode(&m); err != nil {
		return nil, []Problem{{Message: cleanYAMLError(err)}}
	}
	// Remember the line of each step and note, for later messages.
	doc := root.Content[0]
	for i := 0; i+1 < len(doc.Content); i += 2 {
		switch doc.Content[i].Value {
		case "steps":
			for j, s := range doc.Content[i+1].Content {
				if j < len(m.Steps) {
					m.Steps[j].line = s.Line
				}
			}
		case "notes":
			for j, s := range doc.Content[i+1].Content {
				if j < len(m.Notes) {
					m.Notes[j].line = s.Line
				}
			}
		}
	}
	var probs []Problem
	if strings.TrimSpace(m.Workflow) == "" {
		probs = append(probs, Problem{Line: 1, Message: "give the workflow a name: workflow: My workflow"})
	}
	return &m, probs
}

func cleanYAMLError(err error) string {
	s := strings.TrimPrefix(err.Error(), "yaml: ")
	s = strings.ReplaceAll(s, "unmarshal errors:\n  ", "")
	s = strings.ReplaceAll(s, " in type manifest.Step", " in a step")
	s = strings.ReplaceAll(s, " in type manifest.Workflow", "")
	s = strings.ReplaceAll(s, " in type manifest.Note", " in a note")
	return s
}

// Catalog gives what Build and Export need from the server.
type Catalog struct {
	Types map[string]nodes.Descriptor
	// ConnectionID resolves a connection name (or id) to its id.
	ConnectionID func(name string) (string, bool)
	// ConnectionName gives the name of a connection id.
	ConnectionName func(id string) string
	// WorkflowName gives the name of a workflow id of the workspace.
	WorkflowName func(id string) string
}

// NewCatalog indexes descriptors by type.
func NewCatalog(ds []nodes.Descriptor) Catalog {
	c := Catalog{Types: map[string]nodes.Descriptor{}}
	for _, d := range ds {
		c.Types[d.Type] = d
	}
	c.ConnectionID = func(string) (string, bool) { return "", false }
	c.ConnectionName = func(id string) string { return id }
	c.WorkflowName = func(id string) string { return id }
	return c
}

// Build turns a manifest into a graph. old is the workflow's current graph
// (nil for a new one): steps keep their id, position, test data and secret
// parameters by name, so an apply round-trip changes nothing it should not.
func Build(m *Workflow, cat Catalog, old *domain.Graph) (domain.Graph, []Problem) {
	var probs []Problem
	add := func(line int, step, msg string, warn bool) {
		probs = append(probs, Problem{Line: line, Step: step, Message: msg, Warning: warn})
	}
	g := domain.Graph{}
	byName := map[string]int{}
	descs := make([]nodes.Descriptor, len(m.Steps))
	for i, s := range m.Steps {
		name := strings.TrimSpace(s.Name)
		if name == "" {
			add(s.line, "", "every step needs a name", false)
			continue
		}
		if name == End {
			add(s.line, name, `"end" is reserved for next: end; choose another name`, false)
			continue
		}
		if _, dup := byName[name]; dup {
			add(s.line, name, "two steps have this name; names must be unique", false)
			continue
		}
		d, ok := cat.Types[s.Type]
		if !ok {
			msg := fmt.Sprintf("unknown type %q", s.Type)
			if s.Type == "" {
				msg = "missing type (see: capi explain types)"
			} else if nodes.Retired(s.Type) {
				msg = nodes.UnknownType(s.Type).Error()
			} else if near := nearest(s.Type, cat.typeNames()); near != "" {
				msg += fmt.Sprintf("; did you mean %q?", near)
			}
			add(s.line, name, msg, false)
			continue
		}
		descs[i] = d
		n := domain.Node{ID: domain.NewID(), Type: s.Type, Name: name, Params: map[string]any{},
			Position: domain.Position{X: -1, Y: -1}, Disabled: s.Disabled, Notes: s.Notes,
			RetryOnFail: s.Retry, ContinueOnFail: s.ContinueOnError}
		var prev *domain.Node
		if old != nil {
			if p := old.Node(name); p != nil && p.Type == s.Type {
				prev = p
				n.ID, n.Position, n.PinnedData = p.ID, p.Position, p.PinnedData
			}
		}
		specs := map[string]nodes.ParamSpec{}
		for _, ps := range d.Params {
			specs[ps.Name] = ps
		}
		for k, v := range s.With {
			if _, known := specs[k]; !known && len(d.Params) > 0 {
				names := make([]string, 0, len(specs))
				for n := range specs {
					names = append(names, n)
				}
				msg := fmt.Sprintf("unknown parameter %q", k)
				if near := nearest(k, names); near != "" {
					msg += fmt.Sprintf("; did you mean %q?", near)
				}
				add(s.line, name, msg+fmt.Sprintf(" (see: capi explain %s)", s.Type), true)
			}
			n.Params[k] = normalize(v)
			if ps, known := specs[k]; known && ps.Type == nodes.TKeyValue {
				// "values: {day: ...}" reads better in a file than the list
				// of {name, value} pairs the steps read: store the list.
				n.Params[k] = nodes.KeyValueList(n.Params[k])
			}
		}
		for _, ps := range d.Params {
			if ps.Secret && n.Params[ps.Name] == nodes.SecretPlaceholder {
				// The export's mark of a secret: keep the saved value.
				if prev != nil && prev.Params[ps.Name] != nil && prev.Params[ps.Name] != nodes.SecretPlaceholder {
					n.Params[ps.Name] = prev.Params[ps.Name]
				} else {
					add(s.line, name, fmt.Sprintf("%s holds the hidden mark of a secret, and this step has no saved secret to keep; type the value", ps.Name), false)
				}
				continue
			}
			if _, set := n.Params[ps.Name]; set {
				continue
			}
			if ps.Secret && prev != nil {
				if v, ok := prev.Params[ps.Name]; ok {
					n.Params[ps.Name] = v // left out (older exports did): keep the saved one
					continue
				}
			}
			if ps.Default != nil {
				n.Params[ps.Name] = normalize(ps.Default)
			}
		}
		for _, msg := range nodes.CheckParams(d, n.Params) {
			add(s.line, name, msg+fmt.Sprintf(" (see: capi explain %s)", s.Type), false)
		}
		if s.Connection != "" {
			id, ok := cat.ConnectionID(s.Connection)
			if !ok {
				add(s.line, name, fmt.Sprintf("there is no connection named %q (see: capi settings connection)", s.Connection), false)
			}
			n.Credential = id
		}
		byName[name] = len(g.Nodes)
		g.Nodes = append(g.Nodes, n)
	}
	if len(Errors(probs)) > 0 {
		return g, probs
	}

	// Links. An unchanged link keeps its id, so re-applying a file changes nothing.
	oldEdges := map[string]string{}
	if old != nil {
		for _, e := range old.Edges {
			oldEdges[e.Source+"."+e.SourcePort+">"+e.Target+"."+e.TargetPort] = e.ID
		}
	}
	inputs := func(d nodes.Descriptor) []string { return d.Inputs }
	edge := func(line int, from string, port string, t Target) {
		ti, ok := byName[t.Step]
		if !ok {
			msg := fmt.Sprintf("next: there is no step named %q", t.Step)
			if near := nearest(t.Step, keys(byName)); near != "" {
				msg += fmt.Sprintf("; did you mean %q?", near)
			}
			add(line, from, msg, false)
			return
		}
		td := descs[stepIndex(m, t.Step)]
		in := t.Input
		if in == "" {
			if len(td.Inputs) == 0 {
				add(line, from, fmt.Sprintf("next: %q starts a workflow (a trigger) and cannot come after another step", t.Step), false)
				return
			}
			in = td.Inputs[0]
		} else if !contains(td.Inputs, in) {
			add(line, from, fmt.Sprintf("next: %q has no input %q (inputs: %s)", t.Step, in, strings.Join(td.Inputs, ", ")), false)
			return
		}
		src := g.Nodes[byName[from]]
		e := domain.Edge{Source: src.ID, SourcePort: port, Target: g.Nodes[ti].ID, TargetPort: in}
		e.ID = oldEdges[e.Source+"."+e.SourcePort+">"+e.Target+"."+e.TargetPort]
		if e.ID == "" {
			e.ID = domain.NewID()
		}
		g.Edges = append(g.Edges, e)
	}
	for i, s := range m.Steps {
		d := descs[i]
		n := g.Nodes[byName[s.Name]]
		outs := nodes.OutputsFor(d, n)
		switch {
		case s.Next != nil && s.Next.End:
		case s.Next != nil:
			for _, port := range s.Next.order {
				p := port
				if p == "" {
					if len(outs) != 1 {
						add(s.line, s.Name, fmt.Sprintf("this step has several outputs (%s): say where each goes, e.g. next: { %s: Step name }", strings.Join(outs, ", "), first(outs)), false)
						break
					}
					p = outs[0]
				} else if !contains(outs, p) {
					add(s.line, s.Name, fmt.Sprintf("next: no output %q (outputs: %s)", p, strings.Join(outs, ", ")), false)
					continue
				}
				for _, t := range s.Next.Ports[port] {
					edge(s.line, s.Name, p, t)
				}
			}
		default:
			if i+1 >= len(m.Steps) || len(outs) == 0 {
				break
			}
			below := m.Steps[i+1]
			if len(inputs(descs[i+1])) == 0 {
				break // the step below is another trigger
			}
			if len(outs) > 1 {
				add(s.line, s.Name, fmt.Sprintf("has several outputs (%s) but no next:, so nothing runs after it", strings.Join(outs, ", ")), true)
				break
			}
			edge(s.line, s.Name, outs[0], Target{Step: below.Name})
		}
	}
	if len(Errors(probs)) > 0 {
		return g, probs
	}
	if err := g.Validate(); err != nil {
		add(0, "", validationMessage(err), false)
		return g, probs
	}

	// Notes come first so that laying out new steps keeps the steps of a note
	// together; then positions: keep the canvas when every step was already
	// there, lay out the rest, and fit the notes around their steps.
	for _, nt := range m.Notes {
		note := domain.Note{ID: domain.NewID(), Text: nt.Text, Color: nt.Color, Width: 320, Height: 160}
		if nt.Color != "" && !contains(domain.NoteColors, nt.Color) {
			add(nt.line, "", fmt.Sprintf("note color must be one of %s", strings.Join(domain.NoteColors, ", ")), false)
		}
		if old != nil {
			for _, on := range old.Notes {
				if on.Text == nt.Text {
					note.ID, note.Position, note.Width, note.Height = on.ID, on.Position, on.Width, on.Height
				}
			}
		}
		for _, a := range nt.Around {
			i, ok := byName[a]
			if !ok {
				add(nt.line, "", fmt.Sprintf("note: there is no step named %q", a), false)
				continue
			}
			note.Around = append(note.Around, g.Nodes[i].ID)
		}
		if len(note.Around) == 0 && note.Position == (domain.Position{}) {
			note.Position = domain.Position{X: 0, Y: -220}
		}
		g.Notes = append(g.Notes, note)
	}
	domain.AutoLayout(&g)
	for i := range g.Notes {
		if len(g.Notes[i].Around) > 0 {
			domain.FrameNote(&g, &g.Notes[i], g.Notes[i].Around)
		}
	}
	return g, probs
}

func validationMessage(err error) string {
	var ve *domain.ValidationError
	if errors.As(err, &ve) {
		return ve.Message
	}
	return err.Error()
}

func (c Catalog) typeNames() []string {
	out := make([]string, 0, len(c.Types))
	for t := range c.Types {
		out = append(out, t)
	}
	return out
}

func stepIndex(m *Workflow, name string) int {
	for i, s := range m.Steps {
		if s.Name == name {
			return i
		}
	}
	return -1
}

// normalize copies a YAML value into the shapes JSON gives the engine:
// map[string]any, []any and float64 numbers.
func normalize(v any) any {
	switch t := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(t))
		for k, x := range t {
			out[k] = normalize(x)
		}
		return out
	case map[any]any:
		out := make(map[string]any, len(t))
		for k, x := range t {
			out[fmt.Sprint(k)] = normalize(x)
		}
		return out
	case []any:
		out := make([]any, len(t))
		for i, x := range t {
			out[i] = normalize(x)
		}
		return out
	case []string:
		out := make([]any, len(t))
		for i, x := range t {
			out[i] = x
		}
		return out
	case int:
		return float64(t)
	case int64:
		return float64(t)
	case uint64:
		return float64(t)
	}
	return v
}

// Export writes a workflow as a manifest: steps in running order, next: only
// where the flow is not simply "the step below", parameters left at their
// default and secret parameters shown as nodes.SecretPlaceholder.
func Export(wf domain.Workflow, project string, cat Catalog) ([]byte, error) {
	g := wf.Graph
	order := runningOrder(g)
	pos := map[string]int{}
	for i, id := range order {
		pos[id] = i
	}
	m := Workflow{Workflow: wf.Name, Project: project, Description: wf.Description}
	if wf.ErrorWorkflowID != "" {
		m.Settings = &Settings{ErrorWorkflow: cat.WorkflowName(wf.ErrorWorkflowID)}
	}
	for i, id := range order {
		n := g.Node(id)
		d := cat.Types[n.Type]
		s := Step{Name: n.Name, Type: n.Type, Disabled: n.Disabled, Notes: n.Notes,
			Retry: n.RetryOnFail, ContinueOnError: n.ContinueOnFail}
		if n.Credential != "" {
			s.Connection = cat.ConnectionName(n.Credential)
		}
		specs := map[string]nodes.ParamSpec{}
		for _, ps := range d.Params {
			specs[ps.Name] = ps
		}
		for k, v := range n.Params {
			ps, known := specs[k]
			if known && ps.Secret {
				if v == nil || v == "" {
					continue
				}
				v = nodes.SecretPlaceholder // shown as set, never as its value
			} else if known && ps.Default != nil && reflect.DeepEqual(normalize(ps.Default), v) {
				continue
			}
			if s.With == nil {
				s.With = map[string]any{}
			}
			s.With[k] = v
		}

		// What the file would mean without next:, against what the graph has.
		outs := nodes.OutputsFor(d, *n)
		var implicit []domain.Edge
		if len(outs) == 1 && i+1 < len(order) {
			below := g.Node(order[i+1])
			if bd, ok := cat.Types[below.Type]; ok && len(bd.Inputs) > 0 {
				implicit = []domain.Edge{{Source: n.ID, SourcePort: outs[0], Target: below.ID, TargetPort: bd.Inputs[0]}}
			}
		}
		actual := g.Outgoing(n.ID)
		if !sameEdges(actual, implicit) {
			s.Next = nextOf(g, cat, actual, outs)
		}
		m.Steps = append(m.Steps, s)
	}
	for _, nt := range g.Notes {
		note := Note{Text: nt.Text, Color: nt.Color}
		around := nt.Around
		if len(around) == 0 {
			around = domain.NoteSteps(&g, &nt) // notes saved before they kept their steps
		}
		for _, id := range around {
			if n := g.Node(id); n != nil {
				note.Around = append(note.Around, n.Name)
			}
		}
		m.Notes = append(m.Notes, note)
	}
	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(m); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func nextOf(g domain.Graph, cat Catalog, edges []domain.Edge, outs []string) *Next {
	nx := &Next{Ports: map[string][]Target{}}
	if len(edges) == 0 {
		nx.End = true
		return nx
	}
	for _, e := range edges {
		t := g.Node(e.Target)
		tgt := Target{Step: t.Name}
		if d := cat.Types[t.Type]; len(d.Inputs) > 0 && e.TargetPort != d.Inputs[0] {
			tgt.Input = e.TargetPort
		}
		port := e.SourcePort
		if len(outs) == 1 {
			port = ""
		}
		if _, seen := nx.Ports[port]; !seen {
			nx.order = append(nx.order, port)
		}
		nx.Ports[port] = append(nx.Ports[port], tgt)
	}
	// Outputs in the step's own order (true before false).
	sort.SliceStable(nx.order, func(i, j int) bool { return indexOf(outs, nx.order[i]) < indexOf(outs, nx.order[j]) })
	return nx
}

func sameEdges(a, b []domain.Edge) bool {
	if len(a) != len(b) {
		return false
	}
	key := func(e domain.Edge) string { return e.SourcePort + ">" + e.Target + ":" + e.TargetPort }
	seen := map[string]int{}
	for _, e := range a {
		seen[key(e)]++
	}
	for _, e := range b {
		if seen[key(e)] == 0 {
			return false
		}
		seen[key(e)]--
	}
	return true
}

// runningOrder sorts steps so each comes after the steps feeding it,
// following a step's single successor when it can (so most links need no
// next:) and otherwise going left to right, top to bottom on the canvas.
func runningOrder(g domain.Graph) []string {
	indeg := map[string]int{}
	for _, e := range g.Edges {
		indeg[e.Target]++
	}
	placed := map[string]bool{}
	var order []string
	less := func(a, b *domain.Node) bool {
		if a.Position.X != b.Position.X {
			return a.Position.X < b.Position.X
		}
		return a.Position.Y < b.Position.Y
	}
	for len(order) < len(g.Nodes) {
		var pick *domain.Node
		if len(order) > 0 {
			for _, e := range g.Outgoing(order[len(order)-1]) {
				if !placed[e.Target] && indeg[e.Target] == 0 {
					if t := g.Node(e.Target); pick == nil || less(t, pick) {
						pick = t
					}
				}
			}
		}
		if pick == nil {
			for i := range g.Nodes {
				n := &g.Nodes[i]
				if !placed[n.ID] && indeg[n.ID] == 0 && (pick == nil || less(n, pick)) {
					pick = n
				}
			}
		}
		if pick == nil { // a cycle; should not happen in a valid graph
			for i := range g.Nodes {
				if !placed[g.Nodes[i].ID] {
					pick = &g.Nodes[i]
					break
				}
			}
		}
		placed[pick.ID] = true
		order = append(order, pick.ID)
		for _, e := range g.Outgoing(pick.ID) {
			indeg[e.Target]--
		}
	}
	return order
}

func contains(list []string, s string) bool { return indexOf(list, s) < len(list) }

func indexOf(list []string, s string) int {
	for i, x := range list {
		if x == s {
			return i
		}
	}
	return len(list)
}

func first(l []string) string {
	if len(l) == 0 {
		return ""
	}
	return l[0]
}

func keys(m map[string]int) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// nearest suggests the closest known word for a typo.
func nearest(s string, options []string) string {
	best, bestD := "", max(3, len(s)/3)+1
	for _, o := range options {
		if d := distance(strings.ToLower(s), strings.ToLower(o)); d < bestD {
			best, bestD = o, d
		}
	}
	return best
}

func distance(a, b string) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			c := 1
			if a[i-1] == b[j-1] {
				c = 0
			}
			cur[j] = min(prev[j]+1, cur[j-1]+1, prev[j-1]+c)
		}
		prev = cur
	}
	return prev[len(b)]
}
