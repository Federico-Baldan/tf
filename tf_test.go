package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/charmbracelet/lipgloss"
	"github.com/muesli/termenv"

	tea "github.com/charmbracelet/bubbletea"
)

// planFixture mirrors real `terraform show -json` output for each kind of
// change (captured from terraform 1.17).
const planFixture = `{"resource_changes":[
 {"address":"t.create","change":{"actions":["create"]}},
 {"address":"t.update","change":{"actions":["update"]}},
 {"address":"t.replace","change":{"actions":["delete","create"]}},
 {"address":"t.delete","change":{"actions":["delete"]}},
 {"address":"t.noop","change":{"actions":["no-op"]}},
 {"address":"t.imp_only","change":{"actions":["no-op"],"importing":{"id":"1"}}},
 {"address":"t.imp_update","change":{"actions":["update"],"importing":{"id":"2"}}},
 {"address":"t.moved","previous_address":"t.old","change":{"actions":["no-op"]}},
 {"address":"t.forgotten","change":{"actions":["forget"]}},
 {"address":"t.fcreate","change":{"actions":["forget","create"]}},
 {"address":"t.cbd","change":{"actions":["create","forget"]}},
 {"address":"t.read","change":{"actions":["read"]}}
],"action_invocations":[{"address":"action.x.y"}]}`

func TestKindAndCounts(t *testing.T) {
	var p Plan
	if err := json.Unmarshal([]byte(planFixture), &p); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"t.create": actCreate, "t.update": actUpdate, "t.replace": actReplace,
		"t.delete": actDelete, "t.noop": actNoop, "t.imp_only": actImport,
		"t.imp_update": actUpdate, "t.moved": actMove, "t.forgotten": actForget,
		// lifecycle { destroy = false } replaces: the old object is forgotten, not destroyed
		"t.fcreate": actCreate, "t.cbd": actCreate, "t.read": actRead,
	}
	for _, rc := range p.ResourceChanges {
		if got := kindOf(rc); got != want[rc.Address] {
			t.Errorf("%s: kind %q, want %q", rc.Address, got, want[rc.Address])
		}
	}
	c := countPlan(&p)
	// imp_update counts as a change; imp_only, moved and forgotten are state-only
	wantC := planCounts{add: 3, change: 2, destroy: 1, replace: 1, imports: 2, stateOnly: 3, reads: 1, invokes: 1}
	if c != wantC {
		t.Errorf("counts %+v, want %+v", c, wantC)
	}
	if c.total() != 11 { // 3+2+1+1 changes, 3 state-only, 1 action
		t.Errorf("total %d, want 11", c.total())
	}
	if c.hooks() != 9 { // replace emits delete + create, a deferred read one pair
		t.Errorf("hooks %d, want 9", c.hooks())
	}
}

func TestNoteOf(t *testing.T) {
	rc := &ResourceChange{Address: "t.b", PreviousAddress: "t.a", Change: &ChangeRepr{Importing: &Importing{ID: "42"}}}
	if got := noteOf(rc, actUpdate); got != "imported from 42, moved from t.a" {
		t.Errorf("got %q", got)
	}
	if got := noteOf(rc, actImport); got != "id 42, moved from t.a" {
		t.Errorf("got %q", got)
	}
	f := &ResourceChange{Address: "t.f", ActionReason: "delete_because_no_resource_config", Change: &ChangeRepr{}}
	if got := noteOf(f, actForget); got != "" {
		t.Errorf("forget should carry no delete reason, got %q", got)
	}
	fc := &ResourceChange{Address: "t.fc", Change: &ChangeRepr{Actions: []string{"forget", "create"}}}
	if got := noteOf(fc, actCreate); got != "old object forgotten, not destroyed" {
		t.Errorf("got %q", got)
	}
}

func TestUnsetVars(t *testing.T) {
	diag := func(name string) *Diagnostic {
		return &Diagnostic{
			Severity: "error", Summary: "No value for required variable",
			Detail: `The root module input variable "` + name + `" is not set, and has no default value.`,
			Range:  &DiagRange{Filename: "variables.tf"},
		}
	}
	other := &Diagnostic{Severity: "error", Summary: "Invalid expression"}
	warn := &Diagnostic{Severity: "warning", Summary: "Deprecated"}

	m := model{diags: []*Diagnostic{diag("env"), warn, diag("zones")}}
	got := m.unsetVars()
	if len(got) != 2 || got[0].name != "env" || got[1].name != "zones" {
		t.Fatalf("got %+v", got)
	}
	if got[0].where() != "variables.tf:0" {
		t.Errorf("where %q", got[0].where())
	}

	// any other error means prompting can't fix it
	if m := (model{diags: []*Diagnostic{diag("env"), other}}); m.unsetVars() != nil {
		t.Error("mixed errors must not prompt")
	}
	// a variable we already supplied and that is still unset must not loop
	if m := (model{diags: []*Diagnostic{diag("env")}, vars: []string{"TF_VAR_env=x"}}); m.unsetVars() != nil {
		t.Error("already-supplied variable must not prompt again")
	}
}

func TestMasked(t *testing.T) {
	for name, want := range map[string]bool{"db_password": true, "db_pwd": true, "api_token": true, "ssh_key": true, "env": false, "region": false} {
		if got := (pendingVar{name: name}).masked(); got != want {
			t.Errorf("%s: masked %v, want %v", name, got, want)
		}
	}
	// declared sensitive wins over the name
	if !(pendingVar{name: "region", sensitive: true}).masked() {
		t.Error("sensitive declaration must mask")
	}
}

func TestParseArgs(t *testing.T) {
	o := parseArgs("apply", []string{"-var", "a=1", "-parallelism=2", "-json", "-auto-approve", "-out", "x.tfplan"})
	if !o.autoApprove || o.planOut != "x.tfplan" {
		t.Errorf("flags not parsed: %+v", o)
	}
	if !reflect.DeepEqual(o.planArgs, []string{"-var", "a=1"}) {
		t.Errorf("planArgs %v", o.planArgs)
	}
	if !reflect.DeepEqual(o.shared, []string{"-parallelism=2"}) {
		t.Errorf("shared %v", o.shared)
	}
	if o := parseArgs("apply", []string{"saved.tfplan"}); o.planFileArg != "saved.tfplan" {
		t.Errorf("plan file arg: %+v", o)
	}
	// a space-separated value must stay attached to its flag
	o = parseArgs("plan", []string{"-generate-config-out", "gen.tf"})
	if !reflect.DeepEqual(o.planArgs, []string{"-generate-config-out", "gen.tf"}) {
		t.Errorf("generate-config-out: %v", o.planArgs)
	}
}

func TestDiffResource(t *testing.T) {
	var ch ChangeRepr
	err := json.Unmarshal([]byte(`{"actions":["update"],
		"before":{"a":"x","same":1},"after":{"a":"y","same":1,"n":"new"},
		"after_unknown":{"id":true}}`), &ch)
	if err != nil {
		t.Fatal(err)
	}
	got := diffResource(&ch)
	want := []diffLine{
		{sym: '~', key: "a", old: `"x"`, new: `"y"`},
		{sym: '+', key: "id", new: "(known after apply)"},
		{sym: '+', key: "n", new: `"new"`},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}

func diffOf(t *testing.T, js string) []diffLine {
	t.Helper()
	var ch ChangeRepr
	if err := json.Unmarshal([]byte(js), &ch); err != nil {
		t.Fatal(err)
	}
	return diffResource(&ch)
}

// terraform flags a sensitive collection once, on the collection itself; its
// elements must not leak.
func TestSensitiveCollectionNotLeaked(t *testing.T) {
	lines := diffOf(t, `{"actions":["create"],
		"after":{"input":{"m":{"a":"topsecret"},"l":["topsecret"],"s":"plain"}},
		"after_sensitive":{"input":{"m":true,"l":true}}}`)
	for _, l := range lines {
		if strings.Contains(l.new+l.old, "topsecret") {
			t.Errorf("leaked: %+v", l)
		}
	}
	var sawPlain bool
	for _, l := range lines {
		sawPlain = sawPlain || (l.key == "input.s" && l.new == `"plain"`)
	}
	if !sawPlain {
		t.Errorf("non-sensitive sibling lost: %+v", lines)
	}
}

// a whole object turning unknown is one line, not one "-" per element
func TestUnknownCollectionCollapsed(t *testing.T) {
	got := diffOf(t, `{"actions":["update"],
		"before":{"output":{"a":"one","b":"x"}},"after":{},
		"after_unknown":{"output":true}}`)
	if len(got) != 1 || got[0].sym != '~' || got[0].key != "output" || got[0].new != "(known after apply)" {
		t.Fatalf("got %+v", got)
	}
	if !strings.Contains(got[0].old, `"a":"one"`) {
		t.Errorf("old value lost: %q", got[0].old)
	}
}

func TestRenderVal(t *testing.T) {
	if got := renderVal("a&b<c>d"); got != `"a&b<c>d"` {
		t.Errorf("html-escaped: %s", got)
	}
	for _, prefix := range []string{"", "x", "xy"} { // shifts where the cut falls
		s := renderVal(prefix + strings.Repeat("è", 70))
		if !utf8.ValidString(s) || utf8.RuneCountInString(s) > maxDiffValueLen {
			t.Errorf("prefix %q: valid=%v runes=%d", prefix, utf8.ValidString(s), utf8.RuneCountInString(s))
		}
	}
}

// -refresh-only plans have drift but no resource changes
func TestDriftedRefreshOnly(t *testing.T) {
	var p Plan
	js := `{"applyable":true,"resource_changes":[],"resource_drift":[
		{"address":"a","change":{"actions":["delete"]}},
		{"address":"b","change":{"actions":["no-op"]}}]}`
	if err := json.Unmarshal([]byte(js), &p); err != nil {
		t.Fatal(err)
	}
	if d := p.drifted(); !p.Applyable || len(d) != 1 || d[0].Address != "a" {
		t.Errorf("drifted %+v applyable %v", d, p.Applyable)
	}
}

// the old value of a collection that turns unknown must not reveal a
// sensitive element inside it
func TestSensitiveInsideCollapsedCollection(t *testing.T) {
	got := diffOf(t, `{"actions":["update"],
		"before":{"input":{"pw":"TOPSECRET","b":"x"}},"after":{},
		"before_sensitive":{"input":{"pw":true}},
		"after_unknown":{"input":true}}`)
	if len(got) != 1 {
		t.Fatalf("got %+v", got)
	}
	if strings.Contains(got[0].old, "TOPSECRET") || got[0].old != "(sensitive)" {
		t.Errorf("leaked: %+v", got[0])
	}
}

func TestVarEnv(t *testing.T) {
	o := parseArgs("apply", []string{"-var", "a=1", "-var=b=c=d", "-var-file=x.tfvars"})
	if want := []string{"TF_VAR_a=1", "TF_VAR_b=c=d"}; !reflect.DeepEqual(o.varEnv, want) {
		t.Errorf("varEnv %v, want %v", o.varEnv, want)
	}
	if o := parseArgs("plan", []string{"-invoke", "action.a.b"}); !reflect.DeepEqual(o.planArgs, []string{"-invoke", "action.a.b"}) {
		t.Errorf("-invoke value detached: %v", o.planArgs)
	}
}

func TestDeclSensitive(t *testing.T) {
	dir := t.TempDir()
	tf := `variable "plain" {
  type = string
}

variable "hidden" {
  type = string
  validation {
    condition     = length(var.hidden) > 0
    error_message = "x"
  }
  sensitive = true
}

variable "inline" { sensitive = true }
`
	if err := os.WriteFile(filepath.Join(dir, "variables.tf"), []byte(tf), 0o600); err != nil {
		t.Fatal(err)
	}
	for line, want := range map[int]bool{1: false, 5: true, 14: true} {
		if got := declSensitive(dir, "variables.tf", line); got != want {
			t.Errorf("line %d: got %v, want %v", line, got, want)
		}
	}
	if declSensitive(dir, "missing.tf", 1) {
		t.Error("unreadable file must not claim sensitive")
	}
}

// the plan's warnings survive into the recap after apply, without duplicates
func TestRecapKeepsPlanWarnings(t *testing.T) {
	w := &Diagnostic{Severity: "warning", Summary: "Deprecated", Detail: "old"}
	dup := &Diagnostic{Severity: "warning", Summary: "Deprecated", Detail: "old"}
	e := &Diagnostic{Severity: "error", Summary: "Boom"}
	m := model{width: 80, carried: []*Diagnostic{w}, diags: []*Diagnostic{dup, e}}
	m.appendDiagRecap()
	var warnings, errs int
	for _, l := range m.final {
		warnings += strings.Count(l, "Warning:")
		errs += strings.Count(l, "Error:")
	}
	if warnings != 1 || errs != 1 {
		t.Errorf("warnings=%d errors=%d, lines=%q", warnings, errs, m.final)
	}
}

// enter/space on a blank separator row used to open node 0 (or panic with no nodes)
func TestToggleOnBlankRow(t *testing.T) {
	m := model{rows: []row{{kind: rowBlank}, {kind: rowSection, nodeIdx: -1}}}
	m.toggleAt(0)
	m.toggleAt(1)
	m.nodes = []*node{{addr: "a"}}
	m.rows = []row{{kind: rowBlank}, {kind: rowNode, nodeIdx: 0}}
	m.plan = &Plan{}
	m.toggleAt(0)
	if m.nodes[0].expanded {
		t.Error("blank row toggled node 0")
	}
}

func TestStartErrShown(t *testing.T) {
	m := model{}
	m.appendStartErr(os.ErrNotExist)
	if len(m.final) != 1 {
		t.Fatalf("final %q", m.final)
	}
	m = model{diags: []*Diagnostic{{Severity: "error"}}}
	m.appendStartErr(os.ErrNotExist)
	if len(m.final) != 0 {
		t.Error("must not add noise when terraform produced diagnostics")
	}
}

// keys with dots must not be taken for nesting: "app" being unknown must not
// hide a change to "app.kubernetes.io/name"
func TestDottedKeys(t *testing.T) {
	got := diffOf(t, `{"actions":["update"],
		"before":{"labels":{"app":"a","app.kubernetes.io/name":"old"}},
		"after":{"labels":{"app.kubernetes.io/name":"new"}},
		"after_unknown":{"labels":{"app":true}}}`)
	if len(got) != 2 ||
		got[0].key != "labels.app" || got[0].new != "(known after apply)" ||
		got[1].key != "labels.app.kubernetes.io/name" || got[1].old != `"old"` || got[1].new != `"new"` {
		t.Fatalf("got %+v", got)
	}
}

// a sensitive flag on the root covers everything below it
func TestRootSensitive(t *testing.T) {
	for _, l := range diffOf(t, `{"actions":["update"],"before":{"a":"OLDSECRET"},"after":{"a":"NEWSECRET"},
		"before_sensitive":true,"after_sensitive":true}`) {
		if strings.Contains(l.old+l.new, "SECRET") {
			t.Errorf("leaked: %+v", l)
		}
	}
}

// replace_paths steps map onto the same path form as the diff keys
func TestForcesReplacementPath(t *testing.T) {
	got := diffOf(t, `{"actions":["delete","create"],
		"before":{"tags":{"a.b":"x"},"l":[{"n":1}]},"after":{"tags":{"a.b":"y"},"l":[{"n":2}]},
		"replace_paths":[["tags","a.b"],["l",0,"n"]]}`)
	if len(got) != 2 || !got[0].forces || !got[1].forces || got[1].key != "tags.a.b" {
		t.Fatalf("got %+v", got)
	}
}

func TestClean(t *testing.T) {
	if got := clean("a\x1b]0;PWNED\x07b\u009bc"); strings.ContainsAny(got, "\x1b\x07\u009b") || !strings.Contains(got, "PWNED") {
		t.Errorf("got %q", got)
	}
	if clean("ok\nline") != "ok\nline" {
		t.Error("newlines must survive (diagnostics are split on them)")
	}
	// JSON already escapes ESC; DEL and the C1 range (U+009B is CSI to some terminals) it does not
	if got := renderVal("k\x1b[31m\u009b31m\x7f"); strings.ContainsAny(got, "\x1b\u009b\x7f") {
		t.Errorf("value not sanitised: %q", got)
	}
}

func TestDeclinedExitCodes(t *testing.T) {
	for _, tc := range []struct {
		sub  string
		want int
	}{{"apply", 1}, {"destroy", 1}, {"plan", 0}} {
		m := model{stage: stageReview, cfg: config{sub: tc.sub}, plan: &Plan{}}
		next, _ := m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("q")})
		if got := next.(model).exitCode; got != tc.want {
			t.Errorf("%s: q exits %d, want %d", tc.sub, got, tc.want)
		}
	}
}

// the confirm prompt needs an explicit y; enter must not apply
func TestEnterDoesNotConfirm(t *testing.T) {
	m := model{stage: stageReview, confirm: true, cfg: config{sub: "apply"}, plan: &Plan{}}
	next, _ := m.handleKey(tea.KeyMsg{Type: tea.KeyEnter})
	if got := next.(model); got.stage != stageReview || got.confirm {
		t.Errorf("enter changed stage to %v (confirm=%v)", got.stage, got.confirm)
	}
}

// a plan that ends normally after we asked it to stop is still an interrupted run
func TestInterruptedPlanThatFinishes(t *testing.T) {
	m := model{stage: stagePlanning, interrupted: true, cfg: config{sub: "apply"}}
	next, cmd := m.handleExit(exitMsg{phase: "plan", code: 0})
	got := next.(model)
	if got.exitCode != 1 || !got.quitting || cmd == nil {
		t.Errorf("exit=%d quitting=%v", got.exitCode, got.quitting)
	}
}

// prompts follow declaration order, not terraform's random report order
func TestUnsetVarsDeclarationOrder(t *testing.T) {
	mk := func(name string, line int) *Diagnostic {
		return &Diagnostic{
			Severity: "error", Summary: "No value for required variable",
			Detail: `The root module input variable "` + name + `" is not set, and has no default value.`,
			Range: &DiagRange{Filename: "variables.tf", Start: struct {
				Line int `json:"line"`
			}{line}},
		}
	}
	m := model{diags: []*Diagnostic{mk("c", 30), mk("a", 2), mk("b", 10)}}
	var names []string
	for _, v := range m.unsetVars() {
		names = append(names, v.name)
	}
	if !reflect.DeepEqual(names, []string{"a", "b", "c"}) {
		t.Errorf("order %v", names)
	}
}

func TestStateFlagsReachApply(t *testing.T) {
	o := parseArgs("apply", []string{"-state=a.tfstate", "-state-out", "b.tfstate", "-backup=c", "-input=false", "-refresh-only"})
	if want := []string{"-state=a.tfstate", "-state-out", "b.tfstate", "-backup=c"}; !reflect.DeepEqual(o.shared, want) {
		t.Errorf("shared %v, want %v", o.shared, want)
	}
	if !o.noInput || !o.refreshOnly {
		t.Errorf("noInput=%v refreshOnly=%v", o.noInput, o.refreshOnly)
	}
}

func policyDoc(bucket string) string {
	return `{"Version":"2012-10-17","Statement":[{"Sid":"ReadOnly","Effect":"Allow",` +
		`"Principal":{"AWS":"arn:aws:iam::123456789012:root"},"Action":["s3:GetObject","s3:ListBucket"],` +
		`"Resource":["arn:aws:s3:::` + bucket + `","arn:aws:s3:::` + bucket + `/*"]}]}`
}

// a JSON document held in a string (IAM policies, jsonencode) is diffed
// inside, as terraform does: past the value cut-off both sides used to
// print the same and the change was invisible
func TestJSONStringDiffedInside(t *testing.T) {
	got := diffResource(&ChangeRepr{Actions: []string{"update"},
		Before: map[string]any{"policy": policyDoc("logs-prod"), "name": "p"},
		After:  map[string]any{"policy": policyDoc("logs-PUBLIC"), "name": "p"}})
	want := []diffLine{
		{sym: '~', key: "policy.Statement[0].Resource[0]", old: `"arn:aws:s3:::logs-prod"`, new: `"arn:aws:s3:::logs-PUBLIC"`},
		{sym: '~', key: "policy.Statement[0].Resource[1]", old: `"arn:aws:s3:::logs-prod/*"`, new: `"arn:aws:s3:::logs-PUBLIC/*"`},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

// numbers inside the document are printed as written, not via float64
func TestJSONStringAddedKeyKeepsNumber(t *testing.T) {
	got := diffResource(&ChangeRepr{Actions: []string{"update"},
		Before: map[string]any{"doc": `{"a":1}`},
		After:  map[string]any{"doc": `{"a":1,"big":12345678901234567890}`}})
	want := []diffLine{{sym: '+', key: "doc.big", new: "12345678901234567890"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

// a new resource shows what its document grants, not a cut-off string
func TestJSONStringOnCreate(t *testing.T) {
	got := diffResource(&ChangeRepr{Actions: []string{"create"},
		After: map[string]any{"policy": `{"Effect":"Allow","Action":["s3:*"]}`}})
	want := []diffLine{
		{sym: '+', key: "policy.Action[0]", new: `"s3:*"`},
		{sym: '+', key: "policy.Effect", new: `"Allow"`},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

// same document, different formatting: say so instead of showing nothing
func TestJSONStringWhitespaceOnly(t *testing.T) {
	got := diffResource(&ChangeRepr{Actions: []string{"update"},
		Before: map[string]any{"policy": `{"a":1}`},
		After:  map[string]any{"policy": "{\n  \"a\": 1\n}"}})
	if len(got) != 1 || got[0].sym != '~' || !strings.Contains(got[0].text, "policy") || !strings.Contains(got[0].text, "whitespace") {
		t.Fatalf("got %+v", got)
	}
}

// a key inside the document is user data: a newline in it must not split the
// row over two screen lines
func TestJSONStringKeyStaysOnOneLine(t *testing.T) {
	got := diffResource(&ChangeRepr{Actions: []string{"update"},
		Before: map[string]any{"doc": `{"a\nb":1}`}, After: map[string]any{"doc": `{"a\nb":2}`}})
	if len(got) != 1 || strings.ContainsAny(got[0].key, "\n\r") {
		t.Fatalf("got %+v", got)
	}
}

// a sensitive document stays hidden: expanding it must not leak its contents
func TestSensitiveJSONStringNotExpanded(t *testing.T) {
	got := diffResource(&ChangeRepr{Actions: []string{"update"},
		Before:          map[string]any{"policy": policyDoc("SECRETOLD")},
		After:           map[string]any{"policy": policyDoc("SECRETNEW")},
		BeforeSensitive: map[string]any{"policy": true},
		AfterSensitive:  map[string]any{"policy": true}})
	if len(got) != 1 || got[0].key != "policy" || got[0].old != "(sensitive)" || got[0].new != "(sensitive)" {
		t.Fatalf("got %+v", got)
	}
}

// a document change that forces replacement flags each line inside it
func TestJSONStringForcesReplacement(t *testing.T) {
	got := diffResource(&ChangeRepr{Actions: []string{"delete", "create"},
		Before: map[string]any{"policy": `{"a":1,"b":2}`}, After: map[string]any{"policy": `{"a":3,"b":4}`},
		ReplacePaths: [][]any{{"policy"}}})
	if len(got) != 2 || !got[0].forces || !got[1].forces {
		t.Fatalf("got %+v", got)
	}
}

// a plain string turning into JSON is one ordinary change line
func TestStringBecomesJSON(t *testing.T) {
	got := diffResource(&ChangeRepr{Actions: []string{"update"},
		Before: map[string]any{"v": "plain"}, After: map[string]any{"v": `{"a":1}`}})
	if len(got) != 1 || got[0].key != "v" || got[0].old != `"plain"` {
		t.Fatalf("got %+v", got)
	}
}

// multi-line text (user_data, heredocs, yamlencode) shows the changed lines
func TestMultilineStringDiffedByLine(t *testing.T) {
	got := diffResource(&ChangeRepr{Actions: []string{"update"},
		Before: map[string]any{"user_data": "#!/bin/bash\napt-get update\napt-get install -y nginx=1.24\nsystemctl enable nginx\n"},
		After:  map[string]any{"user_data": "#!/bin/bash\napt-get update\napt-get install -y nginx=1.26\nsystemctl enable nginx\necho done\n"}})
	want := []diffLine{
		{sym: '~', key: "user_data line 3", old: `"apt-get install -y nginx=1.24"`, new: `"apt-get install -y nginx=1.26"`},
		{sym: '+', key: "user_data line 5", new: `"echo done"`},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

func TestMultilineStringLineRemoved(t *testing.T) {
	got := diffResource(&ChangeRepr{Actions: []string{"update"},
		Before: map[string]any{"s": "a\nb\nc"}, After: map[string]any{"s": "a\nc"}})
	want := []diffLine{{sym: '-', key: "s line 2", old: `"b"`}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %+v\nwant %+v", got, want)
	}
}

// a long one-line value that differs past the cut-off is shown from just
// before the first difference, so the two sides never print the same
func TestLongStringChangeVisible(t *testing.T) {
	long := strings.Repeat("x", 150)
	got := diffResource(&ChangeRepr{Actions: []string{"update"},
		Before: map[string]any{"v": long + "OLD"}, After: map[string]any{"v": long + "NEW"}})
	if len(got) != 1 {
		t.Fatalf("got %+v", got)
	}
	l := got[0]
	if !strings.Contains(l.old, "OLD") || !strings.Contains(l.new, "NEW") ||
		utf8.RuneCountInString(l.old) > maxDiffValueLen || utf8.RuneCountInString(l.new) > maxDiffValueLen {
		t.Errorf("change not visible: old=%q new=%q", l.old, l.new)
	}
}

// output changes get the same treatment as attributes
func TestLongOutputChangeVisible(t *testing.T) {
	long := strings.Repeat("y", 150)
	m := model{plan: &Plan{OutputChanges: map[string]*ChangeRepr{
		"o": {Actions: []string{"update"}, Before: long + "OLD", After: long + "NEW"}}}}
	m.rebuildRows()
	for _, r := range m.rows {
		if r.kind == rowDetail && r.key == "o" {
			if !strings.Contains(r.old, "OLD") || !strings.Contains(r.new, "NEW") {
				t.Errorf("change not visible: old=%q new=%q", r.old, r.new)
			}
			return
		}
	}
	t.Fatalf("no output row: %+v", m.rows)
}

// the screen cut must not hide the change either: on a narrow terminal each
// side of "old → new" gets only a couple of dozen cells
func TestRenderAttrKeepsChangeInView(t *testing.T) {
	r := row{kind: rowDetail, keyW: 4, diffLine: diffLine{sym: '~', key: "role",
		old: `"arn:aws:iam::123456789012:role/service-role/app-prod-role"`,
		new: `"arn:aws:iam::123456789012:role/service-role/app-dev-role"`}}
	s := model{}.renderAttr(r, 60)
	if !strings.Contains(s, "prod") || !strings.Contains(s, "dev") {
		t.Errorf("change not in view: %q", s)
	}
}

// a path deep inside a JSON document is cut in its middle before the values
// are: at 80 columns an IAM condition key pushed the row past the edge and
// left four cells per value
func TestLongJSONKeyKeepsValuesInView(t *testing.T) {
	doc := func(org string) string {
		return `{"Statement":[{"Effect":"Allow","Condition":{"StringEquals":{"aws:PrincipalOrgID":"` + org + `"}}}]}`
	}
	row := func(width int) string {
		m := model{stage: stageReview, width: width, height: 20, cfg: config{sub: "plan"}, plan: &Plan{}}
		m.nodes = []*node{{action: actUpdate, addr: "aws_s3_bucket_policy.b", expanded: true,
			detail: diffResource(&ChangeRepr{Actions: []string{"update"},
				Before: map[string]any{"policy": doc("o-abc123def4")}, After: map[string]any{"policy": doc("o-zzz999yyy8")}})}}
		m.rebuildRows()
		for i, r := range m.rows {
			if r.kind == rowDetail {
				s := m.renderRow(i)
				if w := lipgloss.Width(s); w > width {
					t.Errorf("row is %d cells, wider than the %d-cell terminal: %q", w, width, s)
				}
				return s
			}
		}
		t.Fatal("no detail row")
		return ""
	}
	s := row(80)
	for _, want := range []string{"o-abc123def4", "o-zzz999yyy8", "policy.Statement", "PrincipalOrgID"} {
		if !strings.Contains(s, want) {
			t.Errorf("%q not in %q", want, s)
		}
	}
	// with room for everything, the key stays whole
	if s := row(120); !strings.Contains(s, "policy.Statement[0].Condition.StringEquals.aws:PrincipalOrgID") {
		t.Errorf("key cut although the row fits: %q", s)
	}
}

// two sides that print the same (a sensitive value that changed) have no
// difference to bring into view: cutting their start showed "…ve) → …ve)"
func TestRenderAttrSameTextKeepsStart(t *testing.T) {
	sgr := regexp.MustCompile("\x1b\\[[0-9;]*m")
	r := row{kind: rowDetail, keyW: 25, diffLine: diffLine{sym: '~', key: "master_password_secret_ar",
		old: "(sensitive)", new: "(sensitive)"}}
	if s := sgr.ReplaceAllString(model{}.renderAttr(r, 50), ""); strings.Count(s, "(sensiti") != 2 {
		t.Errorf("sensitive marker cut from the start: %q", s)
	}
}

// r asks before re-running the plan: a stray key must not throw the review away
func TestReplanAsksFirst(t *testing.T) {
	m := model{stage: stageReview, width: 100, height: 20, cfg: config{sub: "apply"}, plan: &Plan{}}
	next, cmd := m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	got := next.(model)
	if got.stage != stageReview || !got.replanAsk || cmd != nil {
		t.Fatalf("r alone: stage=%v replanAsk=%v cmd=%v", got.stage, got.replanAsk, cmd != nil)
	}
	if out := got.viewReview(); !strings.Contains(out, "Re-run the plan?") {
		t.Errorf("no confirmation shown:\n%s", out)
	}
	for _, k := range []tea.KeyMsg{{Type: tea.KeyEnter}, {Type: tea.KeyRunes, Runes: []rune("n")}, {Type: tea.KeyRunes, Runes: []rune("r")}} {
		next, cmd := got.handleKey(k)
		if c := next.(model); c.stage != stageReview || c.replanAsk || cmd != nil {
			t.Errorf("%q must cancel: stage=%v replanAsk=%v", k.String(), c.stage, c.replanAsk)
		}
	}
}

// the terminal cuts what passes its right edge, so the keys to answer the
// re-plan question come before the explanation
func TestReplanPromptKeysInView(t *testing.T) {
	sgr := regexp.MustCompile("\x1b\\[[0-9;]*m")
	m := model{stage: stageReview, width: 60, height: 20, cfg: config{sub: "apply"}, plan: &Plan{}, replanAsk: true}
	out := m.viewReview()
	footer := sgr.ReplaceAllString(out[strings.LastIndex(out, "\n")+1:], "")
	i := strings.Index(footer, "yes / no")
	if i < 0 || lipgloss.Width(footer[:i+len("yes / no")]) > m.width {
		t.Errorf("yes / no not within %d cells: %q", m.width, footer)
	}
}

// r then y plans again with the same flags and the variables typed earlier
func TestReplanConfirmed(t *testing.T) {
	m := model{stage: stageReview, cfg: config{sub: "plan"}, plan: &Plan{}, replanAsk: true,
		nodes: []*node{{addr: "a"}}, rows: []row{{kind: rowNode}}, cursor: 3, offset: 2,
		vars: []string{"TF_VAR_x=1"}, cloud: []string{"AWS prod"}, diags: []*Diagnostic{{Severity: "warning"}},
		events: make(chan tea.Msg, 1), proc: &procHolder{}}
	next, cmd := m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("y")})
	got := next.(model)
	if got.stage != stagePlanning || cmd == nil || got.replanAsk {
		t.Fatalf("stage=%v cmd=%v replanAsk=%v", got.stage, cmd != nil, got.replanAsk)
	}
	if got.plan != nil || got.nodes != nil || got.rows != nil || got.cursor != 0 || got.offset != 0 || got.diags != nil || got.cloud != nil {
		t.Errorf("old review state kept: %+v", got)
	}
	if !reflect.DeepEqual(got.vars, []string{"TF_VAR_x=1"}) {
		t.Errorf("typed variables lost: %v", got.vars)
	}
}

// a saved plan file given to apply can't be re-planned
func TestNoReplanForSavedPlan(t *testing.T) {
	m := model{stage: stageReview, width: 100, height: 20, cfg: config{sub: "apply", skipPlan: true}, plan: &Plan{}}
	next, _ := m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("r")})
	if got := next.(model); got.replanAsk {
		t.Error("offered to re-plan a saved plan file")
	}
	if strings.Contains(m.viewReview(), "re-plan") {
		t.Error("footer offers re-plan for a saved plan file")
	}
}

// long addresses are cut in the middle: what tells two instances apart is
// usually the for_each key at the end, and cutting the end made one route
// table association per AZ look the same at 80 columns
func TestLongAddressKeepsItsEnd(t *testing.T) {
	m := model{stage: stageReview, width: 80, height: 20, cfg: config{sub: "plan"}, plan: &Plan{}}
	zones := []string{"eu-west-1a", "eu-west-1b"}
	for _, z := range zones {
		m.nodes = append(m.nodes, &node{action: actCreate,
			addr: `module.network.module.private_subnets.aws_route_table_association.this["` + z + `"]`})
	}
	m.rebuildRows()
	var shown []string
	for i, r := range m.rows {
		if r.kind != rowNode {
			continue
		}
		s := m.renderRow(i)
		if w := lipgloss.Width(s); w > m.width {
			t.Errorf("row is %d cells, wider than the %d-cell terminal: %q", w, m.width, s)
		}
		shown = append(shown, s)
	}
	if len(shown) != 2 || shown[0] == shown[1] {
		t.Fatalf("the two associations look the same: %q", shown)
	}
	for i, z := range zones {
		for _, want := range []string{"module.network.module", `["` + z + `"]`} {
			if !strings.Contains(shown[i], want) {
				t.Errorf("%q not in %q", want, shown[i])
			}
		}
	}
}

func TestTruncMiddle(t *testing.T) {
	for _, c := range []struct {
		in   string
		n    int
		want string
	}{
		{"abcdef", 6, "abcdef"}, // fits
		{"abcdef", 4, "a…ef"},   // the end gets the odd cell
		{"abcdef", 1, "…"},
		{"abcdef", 0, ""},
		{"äöüßéè", 5, "äö…éè"}, // runes, not bytes
	} {
		if got := truncMiddle(c.in, c.n); got != c.want {
			t.Errorf("truncMiddle(%q, %d) = %q, want %q", c.in, c.n, got, c.want)
		}
	}
}

// the cursor row is the one colour not taken from the terminal's palette, so
// it must follow the background: a fixed dark grey made the selected address
// dark text on dark grey on light themes (1.2:1 on One Half Light)
func TestCursorFollowsBackground(t *testing.T) {
	defer lipgloss.SetColorProfile(lipgloss.ColorProfile())
	defer lipgloss.SetHasDarkBackground(lipgloss.HasDarkBackground())
	lipgloss.SetColorProfile(termenv.ANSI256)
	for _, c := range []struct {
		dark      bool
		row, note string // 256-colour SGR codes
	}{
		{true, "48;5;236", "38;5;247"},
		{false, "48;5;255", "38;5;241"},
	} {
		lipgloss.SetHasDarkBackground(c.dark)
		if got := stCursor.Render("x"); !strings.Contains(got, c.row) {
			t.Errorf("dark=%v: cursor row %q, want %s", c.dark, got, c.row)
		}
		if got := stCursorNote.Render("x"); !strings.Contains(got, c.row) || !strings.Contains(got, c.note) {
			t.Errorf("dark=%v: cursor note %q, want %s and %s", c.dark, got, c.row, c.note)
		}
	}
}

// the progress line is a ratatui-style line gauge: the percent first, padded
// so the bar never shifts, then a thick done part and a thin rest. As in
// tqdm the bar has the same one-space margin on both sides, and as in Rich's
// MofNCompleteColumn the done count is padded to the total's width.
func TestProgressLineGauge(t *testing.T) {
	sgr := regexp.MustCompile("\x1b\\[[0-9;]*m")
	for _, c := range []struct {
		done, total int
		pct         string
		thick, thin int
		count       string
	}{
		{0, 9, "  0% ", 0, 24, "0/9"},
		{4, 9, " 44% ", 10, 14, "4/9"},
		{9, 9, "100% ", 24, 0, "9/9"},
		{4, 10, " 40% ", 9, 15, " 4/10"},
		{10, 10, "100% ", 24, 0, "10/10"},
	} {
		m := model{stage: stageApplying, cfg: config{sub: "apply"}, total: c.total, completed: c.done, tasks: map[string]*task{}}
		line := sgr.ReplaceAllString(m.progressLine(time.Second), "")
		want := c.pct + strings.Repeat("━", c.thick) + strings.Repeat("─", c.thin) + " " + c.count
		rest, ok := strings.CutPrefix(line, want)
		if !ok || rest != "" && !strings.HasPrefix(rest, "  ") {
			t.Errorf("%d/%d: got %q, want it to start with %q", c.done, c.total, line, want)
		}
		if strings.Count(line, "%") != 1 {
			t.Errorf("%d/%d: percent shown twice: %q", c.done, c.total, line)
		}
	}
}

// a finished apply holds its full bar on screen for a moment: quitting on
// terraform's exit meant 100% was never drawn (the demo stopped at 8/9)
func TestFinishedApplyShowsFullBar(t *testing.T) {
	m := model{stage: stageApplying, cfg: config{sub: "apply"}, total: 9, completed: 9,
		tasks: map[string]*task{}, startedAt: time.Now(), width: 80, height: 20}
	next, cmd := m.handleExit(exitMsg{phase: "apply", code: 0})
	got := next.(model)
	if v := got.View(); !strings.Contains(v, "9/9") || !strings.Contains(v, "100%") {
		t.Fatalf("finished apply not shown full:\n%s", v)
	}
	if len(got.final) == 0 {
		t.Error("summary lost")
	}
	msg := cmd() // waits out the hold
	if _, ok := msg.(tea.QuitMsg); ok {
		t.Fatal("quit without showing the finished bar")
	}
	next, cmd = got.Update(msg)
	if _, ok := cmd().(tea.QuitMsg); !ok || !next.(model).quitting {
		t.Error("did not quit after the hold")
	}
}

// a failed apply still exits at once: its errors are what matters
func TestFailedApplyQuitsAtOnce(t *testing.T) {
	m := model{stage: stageApplying, cfg: config{sub: "apply"}, total: 9, completed: 3, failed: 1,
		tasks: map[string]*task{}, startedAt: time.Now()}
	if _, cmd := m.handleExit(exitMsg{phase: "apply", code: 1}); cmd == nil {
		t.Fatal("no command")
	} else if _, ok := cmd().(tea.QuitMsg); !ok {
		t.Error("failed apply did not quit at once")
	}
}

// a key during the hold leaves at once; terraform has exited, so there is
// nothing to interrupt
func TestKeyDuringFinishQuits(t *testing.T) {
	m := model{stage: stageApplying, finished: true, cfg: config{sub: "apply"}, tasks: map[string]*task{}}
	next, cmd := m.handleKey(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune("q")})
	if _, ok := cmd().(tea.QuitMsg); !ok || !next.(model).quitting || next.(model).interrupted {
		t.Error("q during the hold should just quit")
	}
}

// the highlight starts only after stallAfter without a finished resource,
// moves right to left, and slows as the bar fills (3, 2, then 1 cell per
// frame), never leaving the bar
func TestSweepBackwardsDecelerating(t *testing.T) {
	if lo, hi := sweep(stallAfter-time.Millisecond, 4, 9); lo != -1 || hi != -1 {
		t.Fatalf("lit before the stall: [%d,%d)", lo, hi)
	}
	for _, c := range []struct{ done, total, speed int }{{1, 9, 3}, {4, 9, 2}, {8, 9, 1}} {
		prev := barW + 1
		for k := 0; k < 6; k++ {
			lo, hi := sweep(stallAfter+time.Duration(k)*tickEvery, c.done, c.total)
			if lo < 0 || hi > barW || hi <= lo {
				t.Fatalf("%d/%d frame %d: [%d,%d) outside the bar", c.done, c.total, k, lo, hi)
			}
			if k > 0 && prev-lo != c.speed {
				t.Errorf("%d/%d frame %d: moved %d cells, want %d to the left", c.done, c.total, k, prev-lo, c.speed)
			}
			prev = lo
		}
		// one pass, then exactly 4 dark frames before the next
		dark := 0
		for k := 6; ; k++ {
			lo, hi := sweep(stallAfter+time.Duration(k)*tickEvery, c.done, c.total)
			if hi > lo && dark > 0 {
				break
			}
			if hi <= lo {
				dark++
			}
		}
		if dark != 4 {
			t.Errorf("%d/%d: %d dark frames between passes, want 4", c.done, c.total, dark)
		}
	}
}

// a stalled apply draws the highlight without changing the gauge's glyphs
func TestProgressLineSweepKeepsGauge(t *testing.T) {
	sgr := regexp.MustCompile("\x1b\\[[0-9;]*m")
	m := model{stage: stageApplying, cfg: config{sub: "apply"}, total: 9, completed: 4,
		tasks: map[string]*task{}, lastDone: time.Now().Add(-stallAfter - 3*tickEvery)}
	line := sgr.ReplaceAllString(m.progressLine(time.Second), "")
	if want := " 44% " + strings.Repeat("━", 10) + strings.Repeat("─", 14) + " 4/9"; !strings.HasPrefix(line, want) {
		t.Fatalf("got %q, want it to start with %q", line, want)
	}
}

// the indeterminate slider is always barW cells and its cyan run moves
func TestSliderWidthAndMotion(t *testing.T) {
	sgr := regexp.MustCompile("\x1b\\[[0-9;]*m")
	seen := map[int]bool{}
	for spin := range 11 {
		s := sgr.ReplaceAllString(model{spin: spin}.slider(), "")
		if n := utf8.RuneCountInString(s); n != barW {
			t.Fatalf("spin %d: %d cells, want %d: %q", spin, n, barW, s)
		}
		seen[strings.Index(s, "━")] = true
	}
	if len(seen) < 5 {
		t.Errorf("run barely moves: start cells %v", seen)
	}
}
