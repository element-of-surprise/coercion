package workflow

import (
	stdjson "encoding/json/v2"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/element-of-surprise/coercion/internal/pluginjson"
	"github.com/go-json-experiment/json"
	"github.com/gostdlib/base/context"

	"github.com/element-of-surprise/coercion/plugins"
	"github.com/element-of-surprise/coercion/plugins/registry"
	"github.com/google/uuid"
	"github.com/gostdlib/base/retry/exponential"

	"github.com/kylelemons/godebug/pretty"
)

func TestWorkflowDurationJSON(t *testing.T) {
	type pluginPayload struct {
		Wait time.Duration `json:",format:iso8601"`
	}

	const stored = `{
		"Name": "stored",
		"PreChecks": {"Delay": "PT1.5S"},
		"Blocks": [{
			"EntranceDelay": "PT1M",
			"ExitDelay": "PT0S",
			"Sequences": [{
				"Actions": [{
					"Timeout": "PT7S",
					"Req": {"Wait": "PT2S"},
					"Attempts": [{"Resp": {"Wait": "PT3S"}}]
				}]
			}]
		}]
	}`

	var p Plan
	if err := json.Unmarshal([]byte(stored), &p); err != nil {
		t.Fatal(err)
	}
	var standardPlan Plan
	if err := stdjson.Unmarshal([]byte(stored), &standardPlan); err != nil {
		t.Fatal(err)
	}
	if standardPlan.PreChecks.Delay != 1500*time.Millisecond ||
		standardPlan.Blocks[0].EntranceDelay != time.Minute ||
		standardPlan.Blocks[0].Sequences[0].Actions[0].Timeout != 7*time.Second {
		t.Fatalf("standard JSON v2 did not decode ISO duration fields: %#v", standardPlan)
	}
	action := p.Blocks[0].Sequences[0].Actions[0]
	if p.PreChecks.Delay != 1500*time.Millisecond ||
		p.Blocks[0].EntranceDelay != time.Minute ||
		p.Blocks[0].ExitDelay != 0 ||
		action.Timeout != 7*time.Second {
		t.Fatalf("plan durations did not decode correctly: %#v", p)
	}

	var req pluginPayload
	if err := json.Unmarshal([]byte(`{"Wait":"PT2S"}`), &req, pluginjson.LegacyFormatTags()); err != nil {
		t.Fatal(err)
	}
	if req.Wait != 2*time.Second {
		t.Fatalf("plugin request duration = %s, want 2s", req.Wait)
	}
	if err := stdjson.Unmarshal([]byte(`{"Wait":"PT2S"}`), &req, pluginjson.LegacyFormatTags()); err != nil {
		t.Fatal(err)
	}
	if req.Wait != 2*time.Second {
		t.Fatalf("standard JSON v2 plugin request duration = %s, want 2s", req.Wait)
	}

	pluginAction := Action{Timeout: time.Second, Req: pluginPayload{Wait: 2 * time.Second}}
	pluginAction.Attempts.Set([]Attempt{{Resp: pluginPayload{Wait: 3 * time.Second}}})
	data, err := json.Marshal(&pluginAction)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"Timeout":"PT1S"`, `"Wait":"PT2S"`, `"Wait":"PT3S"`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("encoded action is missing %s: %s", want, data)
		}
	}
	v2Data, err := stdjson.Marshal(&pluginAction)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(v2Data), `"Timeout":"PT1S"`) ||
		!strings.Contains(string(v2Data), `"Wait":"PT2S"`) ||
		!strings.Contains(string(v2Data), `"Wait":"PT3S"`) {
		t.Errorf("standard JSON v2 action did not preserve ISO duration formats: %s", v2Data)
	}

	data, err = json.Marshal(&p)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"Delay":"PT1.5S"`, `"EntranceDelay":"PT1M"`, `"ExitDelay":"PT0S"`, `"Timeout":"PT7S"`} {
		if !strings.Contains(string(data), want) {
			t.Errorf("stored plan is missing %s: %s", want, data)
		}
	}

	block := Block{EntranceDelay: time.Minute, ExitDelay: 3 * time.Minute}
	if err := json.Unmarshal([]byte(`{"ExitDelay":"PT2S"}`), &block); err != nil {
		t.Fatal(err)
	}
	if block.EntranceDelay != time.Minute || block.ExitDelay != 2*time.Second {
		t.Fatalf("partial block unmarshal changed untouched duration: %#v", block)
	}
}

func TestPlanValidate(t *testing.T) {
	t.Parallel()

	goodPlan := func() *Plan {
		p := Plan{
			Name:           "test",
			Descr:          "test",
			BypassChecks:   &Checks{},
			PreChecks:      &Checks{},
			PostChecks:     &Checks{},
			ContChecks:     &Checks{},
			DeferredChecks: &Checks{},
			Blocks:         []*Block{{}},
		}
		x := func(plan Plan) Plan {
			return plan
		}(p)
		return &x
	}
	expectVals := []validator{
		goodPlan().BypassChecks,
		goodPlan().PreChecks,
		goodPlan().ContChecks,
		goodPlan().PostChecks,
		goodPlan().DeferredChecks,
		goodPlan().DeferredActions,
	}
	for _, v := range goodPlan().Blocks {
		expectVals = append(expectVals, v)
	}
	// withName and withDescr return a good plan with only its Name or Descr replaced.
	withName := func(name string) func() *Plan {
		return func() *Plan {
			p := goodPlan()
			p.Name = name
			return p
		}
	}
	withDescr := func(descr string) func() *Plan {
		return func() *Plan {
			p := goodPlan()
			p.Descr = descr
			return p
		}
	}

	tests := []struct {
		name       string
		plan       func() *Plan
		validators []validator
		err        bool
	}{
		{
			name: "Error: Plan is nil",
			plan: func() *Plan { return nil },
			err:  true,
		},
		{
			name: "Error: Name is empty",
			plan: func() *Plan {
				p := goodPlan()
				p.Name = ""
				return p
			},
			err: true,
		},
		{
			name: "Error: Descr is empty",
			plan: func() *Plan {
				p := goodPlan()
				p.Descr = ""
				return p
			},
			err: true,
		},
		{
			name: "Error: Blocks is nil",
			plan: func() *Plan {
				p := goodPlan()
				p.Blocks = nil
				return p
			},
			err: true,
		},
		{
			name: "Error: Blocks is empty",
			plan: func() *Plan {
				p := goodPlan()
				p.Blocks = []*Block{}
				return p
			},
			err: true,
		},
		{
			name: "Error: State != nil",
			plan: func() *Plan {
				p := goodPlan()
				p.State.Set(State{Status: Running})
				return p
			},
			err: true,
		},
		{
			name:       "Success",
			plan:       goodPlan,
			validators: expectVals,
		},
		// Regression: storage that keeps Name and Descr in HTTP headers (azblob metadata) failed plans that validation
		// had accepted, on a newline, a non-ASCII byte or a long description. Each row breaks one rule on one field.
		{name: "Error: Name over the size limit", plan: withName(strings.Repeat("n", maxPlanNameLen+1)), err: true},
		{name: "Error: Name with a newline", plan: withName("line one\nline two"), err: true},
		{name: "Error: Name with a tab", plan: withName("a\tb"), err: true},
		{name: "Error: Name with a non-ASCII character", plan: withName("caf\u00e9"), err: true},
		{name: "Error: Name with leading whitespace", plan: withName(" name"), err: true},
		{name: "Error: Name with trailing whitespace", plan: withName("name "), err: true},
		{name: "Error: Descr over the size limit", plan: withDescr(strings.Repeat("d", maxPlanDescrLen+1)), err: true},
		{name: "Error: Descr with a carriage return", plan: withDescr("line one\r\nline two"), err: true},
		{name: "Error: Descr with a control character", plan: withDescr("a\x00b"), err: true},
		{name: "Error: Descr with a non-ASCII character", plan: withDescr("caf\u00e9"), err: true},
		{name: "Error: Descr with leading whitespace", plan: withDescr("\ndescr"), err: true},
		{name: "Error: Descr with trailing whitespace", plan: withDescr("descr\n"), err: true},
		{
			name: "Success: a name and a multiline description at their size limits",
			plan: func() *Plan {
				p := goodPlan()
				p.Name = strings.Repeat("n", maxPlanNameLen)
				p.Descr = "line one\n\tline two" + strings.Repeat("d", maxPlanDescrLen-len("line one\n\tline two"))
				return p
			},
			validators: expectVals,
		},
		{
			name: "Error: a Block's BypassIfBypassed lists a Key no earlier Block has",
			plan: func() *Plan {
				p := goodPlan()
				p.Blocks = []*Block{{BypassIfBypassed: []uuid.UUID{NewV7()}}}
				return p
			},
			err: true,
		},
	}
	for _, test := range tests {
		ctx := context.Background()

		p := test.plan()
		gotValidators, err := p.validate(ctx)
		switch {
		case test.err && err == nil:
			t.Errorf("TestPlanValidate(%s): got err == nil, want err != nil", test.name)
			continue
		case !test.err && err != nil:
			t.Errorf("TestPlanValidate(%s): got err != %s, want err == nil", test.name, err)
			continue
		case err != nil:
			continue
		}

		if diff := pretty.Compare(test.validators, gotValidators); diff != "" {
			t.Errorf("TestPlanValidate(%s): returned validators: -want/+got:\n%s", test.name, diff)
		}
	}
}

func TestValidateBypassIfBypassed(t *testing.T) {
	t.Parallel()

	a, b, c := NewV7(), NewV7(), NewV7()

	tests := []struct {
		name   string
		blocks []*Block
		err    bool
	}{
		{
			name: "Success: lists earlier Blocks",
			blocks: []*Block{
				{Name: "a", Key: a},
				{Name: "b", Key: b, BypassIfBypassed: []uuid.UUID{a}},
				{Name: "c", BypassIfBypassed: []uuid.UUID{b, a}},
			},
		},
		{
			name:   "Error: nil Key",
			blocks: []*Block{{Name: "a", Key: a}, {Name: "b", BypassIfBypassed: []uuid.UUID{uuid.Nil}}},
			err:    true,
		},
		{
			name:   "Error: its own Key",
			blocks: []*Block{{Name: "a", Key: a, BypassIfBypassed: []uuid.UUID{a}}},
			err:    true,
		},
		{
			name:   "Error: a later Block's Key",
			blocks: []*Block{{Name: "a", Key: a, BypassIfBypassed: []uuid.UUID{b}}, {Name: "b", Key: b}},
			err:    true,
		},
		{
			name:   "Error: a Key no Block has",
			blocks: []*Block{{Name: "a", Key: a}, {Name: "b", BypassIfBypassed: []uuid.UUID{c}}},
			err:    true,
		},
		{
			name:   "Error: a Key listed twice",
			blocks: []*Block{{Name: "a", Key: a}, {Name: "b", BypassIfBypassed: []uuid.UUID{a, a}}},
			err:    true,
		},
	}

	for _, test := range tests {
		err := validateBypassIfBypassed(test.blocks)
		if test.err != (err != nil) {
			t.Errorf("TestValidateBypassIfBypassed(%s): got err == %v, want err == %v", test.name, err, test.err)
		}
	}
}

func TestBlockBypassed(t *testing.T) {
	t.Parallel()

	block := func(status Status, seqStatus Status) *Block {
		seq := &Sequence{}
		seq.State.Set(State{Status: seqStatus})
		b := &Block{Sequences: []*Sequence{seq}}
		b.State.Set(State{Status: status})
		return b
	}

	tests := []struct {
		name  string
		block *Block
		want  bool
	}{
		{name: "nil Block", block: nil},
		{name: "Completed without starting a Sequence", block: block(Completed, NotStarted), want: true},
		{name: "Completed after running its Sequences", block: block(Completed, Completed)},
		{name: "Not started", block: block(NotStarted, NotStarted)},
		{name: "Failed", block: block(Failed, NotStarted)},
	}

	for _, test := range tests {
		if got := test.block.Bypassed(); got != test.want {
			t.Errorf("TestBlockBypassed(%s): got %v, want %v", test.name, got, test.want)
		}
	}
}

func TestPreCheckValidate(t *testing.T) {
	t.Parallel()

	key := NewV7()
	goodPreChecks := func() *Checks {
		return &Checks{
			Key:     key,
			Actions: []*Action{{}},
		}
	}

	tests := []struct {
		name     string
		preCheck func() *Checks
		mapKeys  []string
		err      bool
		vals     []validator
	}{
		{
			name:     "Success: PreCheck is nil",
			preCheck: func() *Checks { return nil },
		},
		{
			name: "Error: Actions is nil",
			preCheck: func() *Checks {
				p := goodPreChecks()
				p.Actions = nil
				return p
			},
			err: true,
		},
		{
			name: "Error: Actions is empty",
			preCheck: func() *Checks {
				p := goodPreChecks()
				p.Actions = []*Action{}
				return p
			},
			err: true,
		},
		{
			name: "Error: State != nil",
			preCheck: func() *Checks {
				p := goodPreChecks()
				p.State.Set(State{Status: Running})
				return p
			},
			err: true,
		},
		{
			name:     "Error: Duplicate Key",
			preCheck: goodPreChecks,
			mapKeys:  []string{key.String()},
			vals:     []validator{goodPreChecks().Actions[0]},
			err:      true,
		},
		{
			name:     "Success",
			preCheck: goodPreChecks,
			vals:     []validator{goodPreChecks().Actions[0]},
		},
	}

	for _, test := range tests {
		ctx := context.Background()
		set := getKeySet(ctx)
		set.Add(test.mapKeys...)
		ctx = context.WithValue(ctx, keysSet{}, set)
		p := test.preCheck()
		gotValidators, err := p.validate(ctx)
		switch {
		case test.err && err == nil:
			t.Errorf("TestPreCheckValidate(%s): got err == nil, want err != nil", test.name)
			continue
		case !test.err && err != nil:
			t.Errorf("TestPreCheckValidate(%s): got err != %s, want err == nil", test.name, err)
			continue
		case err != nil:
			continue
		}

		if diff := pretty.Compare(test.vals, gotValidators); diff != "" {
			t.Errorf("TestPreCheckValidate(%s): returned validators: -want/+got:\n%s", test.name, diff)
		}
	}
}

func TestPostCheckValidate(t *testing.T) {
	t.Parallel()

	key := NewV7()

	goodPostChecks := func() *Checks {
		return &Checks{
			Key:     key,
			Actions: []*Action{{}},
		}
	}

	tests := []struct {
		name      string
		postCheck func() *Checks
		mapKeys   []string
		err       bool
		vals      []validator
	}{
		{
			name:      "Success: PostChecks is nil",
			postCheck: func() *Checks { return nil },
		},
		{
			name: "Error: Actions is nil",
			postCheck: func() *Checks {
				p := goodPostChecks()
				p.Actions = nil
				return p
			},
			err: true,
		},
		{
			name: "Error: Actions is empty",
			postCheck: func() *Checks {
				p := goodPostChecks()
				p.Actions = []*Action{}
				return p
			},
			err: true,
		},
		{
			name: "Error: State != nil",
			postCheck: func() *Checks {
				p := goodPostChecks()
				p.State.Set(State{Status: Running})
				return p
			},
			err: true,
		},
		{
			name:      "Error: Duplicate Key",
			postCheck: goodPostChecks,
			mapKeys:   []string{key.String()},
			vals:      []validator{goodPostChecks().Actions[0]},
			err:       true,
		},
		{
			name:      "Success",
			postCheck: goodPostChecks,
			vals:      []validator{goodPostChecks().Actions[0]},
		},
	}

	for _, test := range tests {
		ctx := context.Background()
		set := getKeySet(ctx)
		set.Add(test.mapKeys...)
		ctx = context.WithValue(ctx, keysSet{}, set)
		p := test.postCheck()
		gotValidators, err := p.validate(ctx)
		switch {
		case test.err && err == nil:
			t.Errorf("TestPostCheckValidate(%s): got err == nil, want err != nil", test.name)
			continue
		case !test.err && err != nil:
			t.Errorf("TestPostCheckValidate(%s): got err != %s, want err == nil", test.name, err)
			continue
		case err != nil:
			continue
		}

		if diff := pretty.Compare(test.vals, gotValidators); diff != "" {
			t.Errorf("TestPostCheckValidate(%s): returned validators: -want/+got:\n%s", test.name, diff)
		}
	}
}

func TestDeferredCheckValidate(t *testing.T) {
	t.Parallel()

	key := NewV7()
	goodDeferChecks := func() *Checks {
		return &Checks{
			Key:     key,
			Actions: []*Action{{}},
		}
	}

	tests := []struct {
		name       string
		deferCheck func() *Checks
		mapKeys    []string
		err        bool
		vals       []validator
	}{
		{
			name:       "Success: PostChecks is nil",
			deferCheck: func() *Checks { return nil },
		},
		{
			name: "Error: Actions is nil",
			deferCheck: func() *Checks {
				p := goodDeferChecks()
				p.Actions = nil
				return p
			},
			err: true,
		},
		{
			name: "Error: Actions is empty",
			deferCheck: func() *Checks {
				p := goodDeferChecks()
				p.Actions = []*Action{}
				return p
			},
			err: true,
		},
		{
			name: "Error: State != nil",
			deferCheck: func() *Checks {
				p := goodDeferChecks()
				p.State.Set(State{Status: Running})
				return p
			},
			err: true,
		},
		{
			name:       "Error: Duplicate Key",
			deferCheck: goodDeferChecks,
			mapKeys:    []string{key.String()},
			vals:       []validator{goodDeferChecks().Actions[0]},
			err:        true,
		},
		{
			name:       "Success",
			deferCheck: goodDeferChecks,
			vals:       []validator{goodDeferChecks().Actions[0]},
		},
	}

	for _, test := range tests {
		ctx := context.Background()
		set := getKeySet(ctx)
		set.Add(test.mapKeys...)
		ctx = context.WithValue(ctx, keysSet{}, set)
		p := test.deferCheck()
		gotValidators, err := p.validate(ctx)
		switch {
		case test.err && err == nil:
			t.Errorf("TestDeferCheckValidate(%s): got err == nil, want err != nil", test.name)
			continue
		case !test.err && err != nil:
			t.Errorf("TestDeferCheckValidate(%s): got err != %s, want err == nil", test.name, err)
			continue
		case err != nil:
			continue
		}

		if diff := pretty.Compare(test.vals, gotValidators); diff != "" {
			t.Errorf("TestDeferCheckValidate(%s): returned validators: -want/+got:\n%s", test.name, diff)
		}
	}
}

func TestContCheckValidate(t *testing.T) {
	t.Parallel()

	key := NewV7()
	goodContChecks := func() *Checks {
		return &Checks{
			Key:     key,
			Actions: []*Action{{}},
		}
	}

	tests := []struct {
		name      string
		contCheck func() *Checks
		mapKeys   []string
		err       bool
		vals      []validator
	}{
		{
			name:      "Success: ContChecks is nil",
			contCheck: func() *Checks { return nil },
		},
		{
			name: "Error: Actions is nil",
			contCheck: func() *Checks {
				p := goodContChecks()
				p.Actions = nil
				return p
			},
			err: true,
		},
		{
			name: "Error: Actions is empty",
			contCheck: func() *Checks {
				p := goodContChecks()
				p.Actions = []*Action{}
				return p
			},
			err: true,
		},
		{
			name: "Error: State != nil",
			contCheck: func() *Checks {
				p := goodContChecks()
				p.State.Set(State{Status: Running})
				return p
			},
			err: true,
		},
		{
			name:      "Error: Duplicate Key",
			contCheck: goodContChecks,
			mapKeys:   []string{key.String()},
			vals:      []validator{goodContChecks().Actions[0]},
			err:       true,
		},
		{
			name:      "Success",
			contCheck: goodContChecks,
			vals:      []validator{goodContChecks().Actions[0]},
		},
	}

	for _, test := range tests {
		ctx := context.Background()
		set := getKeySet(ctx)
		set.Add(test.mapKeys...)
		ctx = context.WithValue(ctx, keysSet{}, set)
		p := test.contCheck()
		gotValidators, err := p.validate(ctx)
		switch {
		case test.err && err == nil:
			t.Errorf("TestContCheckValidate(%s): got err == nil, want err != nil", test.name)
			continue
		case !test.err && err != nil:
			t.Errorf("TestContCheckValidate(%s): got err != %s, want err == nil", test.name, err)
			continue
		case err != nil:
			continue
		}

		if diff := pretty.Compare(test.vals, gotValidators); diff != "" {
			t.Errorf("TestContCheckValidate(%s): returned validators: -want/+got:\n%s", test.name, diff)
		}
	}
}

func TestBlockValidate(t *testing.T) {
	t.Parallel()

	key := NewV7()
	goodBlock := func() *Block {
		b := Block{
			Key:            key,
			Name:           "block",
			Descr:          "block description",
			BypassChecks:   &Checks{},
			PreChecks:      &Checks{},
			PostChecks:     &Checks{},
			ContChecks:     &Checks{},
			DeferredChecks: &Checks{},
			Sequences:      []*Sequence{{}},
		}
		x := func(block Block) Block {
			return block
		}(b)
		return &x
	}

	tests := []struct {
		name    string
		block   func() *Block
		mapKeys []string
		err     bool
		vals    []validator
	}{
		{
			name:  "Error: Block is nil",
			block: func() *Block { return nil },
			err:   true,
		},
		{
			name: "Error: Name is empty",
			block: func() *Block {
				b := goodBlock()
				b.Name = ""
				return b
			},
			err: true,
		},
		{
			name: "Error: Descr is empty",
			block: func() *Block {
				b := goodBlock()
				b.Descr = ""
				return b
			},
			err: true,
		},
		{
			name: "Error: Sequences is nil",
			block: func() *Block {
				b := goodBlock()
				b.Sequences = nil
				return b
			},
			err: true,
		},
		{
			name: "Error: Sequences is empty",
			block: func() *Block {
				b := goodBlock()
				b.Sequences = []*Sequence{}
				return b
			},
			err: true,
		},
		{
			name: "Error: State is non-nil",
			block: func() *Block {
				b := goodBlock()
				b.State.Set(State{Status: Running})
				return b
			},
			err: true,
		},
		{
			name:    "Error: Duplicate Key",
			block:   goodBlock,
			mapKeys: []string{key.String()},
			vals: []validator{
				goodBlock().BypassChecks,
				goodBlock().PreChecks,
				goodBlock().PostChecks,
				goodBlock().ContChecks,
				goodBlock().DeferredChecks,
				goodBlock().Sequences[0],
			},
			err: true,
		},
		{
			name:  "Success",
			block: goodBlock,
			vals: []validator{
				goodBlock().BypassChecks,
				goodBlock().PreChecks,
				goodBlock().PostChecks,
				goodBlock().ContChecks,
				goodBlock().DeferredChecks,
				goodBlock().Sequences[0],
			},
		},
	}

	for _, test := range tests {
		ctx := context.Background()
		set := getKeySet(ctx)
		set.Add(test.mapKeys...)
		ctx = context.WithValue(ctx, keysSet{}, set)
		b := test.block()
		gotValidators, err := b.validate(ctx)
		switch {
		case test.err && err == nil:
			t.Errorf("TestBlockValidate(%s): got err == nil, want err != nil", test.name)
			continue
		case !test.err && err != nil:
			t.Errorf("TestBlockValidate(%s): got err != %s, want err == nil", test.name, err)
			continue
		case err != nil:
			continue
		}

		if diff := pretty.Compare(test.vals, gotValidators); diff != "" {
			t.Errorf("TestBlockValidate(%s): returned validators: -want/+got:\n%s", test.name, diff)
		}
	}
}

func TestSequenceValidate(t *testing.T) {
	t.Parallel()

	key := NewV7()
	goodSequence := func() *Sequence {
		return &Sequence{
			Key:     key,
			Name:    "sequence",
			Descr:   "sequence description",
			Actions: []*Action{{}},
		}
	}

	tests := []struct {
		name     string
		sequence func() *Sequence
		mapKeys  []string
		err      bool
		vals     []validator
	}{
		{
			name:     "Error: Sequence is nil",
			sequence: func() *Sequence { return nil },
			err:      true,
		},
		{
			name: "Error: Name is empty",
			sequence: func() *Sequence {
				s := goodSequence()
				s.Name = ""
				return s
			},
			err: true,
		},
		{
			name: "Error: Descr is empty",
			sequence: func() *Sequence {
				s := goodSequence()
				s.Descr = ""
				return s
			},
			err: true,
		},
		{
			name: "Error: Actions is nil",
			sequence: func() *Sequence {
				s := goodSequence()
				s.Actions = nil
				return s
			},
			err: true,
		},
		{
			name: "Error: Jobs is empty",
			sequence: func() *Sequence {
				s := goodSequence()
				s.Actions = []*Action{}
				return s
			},
			err: true,
		},
		{
			name: "Error: State is non-nil",
			sequence: func() *Sequence {
				s := goodSequence()
				s.State.Set(State{Status: Running})
				return s
			},
			err: true,
		},
		{
			name:     "Error: Duplicate Key",
			sequence: goodSequence,
			mapKeys:  []string{key.String()},
			vals:     []validator{goodSequence().Actions[0]},
			err:      true,
		},
		{
			name:     "Success",
			sequence: goodSequence,
			vals:     []validator{goodSequence().Actions[0]},
		},
	}

	for _, test := range tests {
		ctx := context.Background()
		set := getKeySet(ctx)
		set.Add(test.mapKeys...)
		ctx = context.WithValue(ctx, keysSet{}, set)
		s := test.sequence()
		gotValidators, err := s.validate(ctx)
		switch {
		case test.err && err == nil:
			t.Errorf("TestSequenceValidate(%s): got err == nil, want err != nil", test.name)
			continue
		case !test.err && err != nil:
			t.Errorf("TestSequenceValidate(%s): got err != %s, want err == nil", test.name, err)
			continue
		case err != nil:
			continue
		}

		if diff := pretty.Compare(test.vals, gotValidators); diff != "" {
			t.Errorf("TestSequenceValidate(%s): returned validators: -want/+got:\n%s", test.name, diff)
		}
	}
}

type validatePlugin struct {
	plugins.Plugin
}

func (validatePlugin) Request() any {
	return struct{}{}
}

func (validatePlugin) Response() any {
	return struct{}{}
}

func (validatePlugin) Name() string {
	return "validatePlugin"
}

func (validatePlugin) RetryPolicy() exponential.Policy {
	return plugins.FastRetryPolicy()
}

func (v validatePlugin) ValidateReq(req any) error {
	if req == nil {
		return errors.New("req is nil")
	}
	if _, ok := req.(string); !ok {
		return errors.New("req is not a string")
	}
	return nil
}

func TestActionValidate(t *testing.T) {
	t.Parallel()

	reg := registry.New()
	reg.Register(validatePlugin{})

	key := NewV7()
	goodAction := func() *Action {
		return &Action{
			Key:      key,
			Name:     "goodAction",
			Descr:    "goodAction",
			Plugin:   "validatePlugin",
			Req:      "goodAction",
			register: reg,
		}
	}

	tests := []struct {
		name    string
		action  func() *Action
		mapKeys []string
		err     bool
	}{
		{
			name: "Error: Action is nil",
			action: func() *Action {
				return nil
			},
			err: true,
		},
		{
			name: "Error: Name is empty",
			action: func() *Action {
				a := goodAction()
				a.Name = ""
				return a
			},
			err: true,
		},
		{
			name: "Error: Descr is empty",
			action: func() *Action {
				a := goodAction()
				a.Descr = ""
				return a
			},
			err: true,
		},
		{
			name: "Error: Plugin is empty",
			action: func() *Action {
				a := goodAction()
				a.Plugin = ""
				return a
			},
			err: true,
		},
		{
			name: "Error: State is not nil",
			action: func() *Action {
				a := goodAction()
				a.State.Set(State{Status: Running})
				return a
			},
			err: true,
		},
		{
			name: "Error: Plugin not found",
			action: func() *Action {
				a := goodAction()
				a.Plugin = "notFound"
				return a
			},
			err: true,
		},
		{
			name: "Error: Req doesn't validate",
			action: func() *Action {
				a := goodAction()
				a.Req = 123
				return a
			},
			err: true,
		},
		{
			name:    "Error: Duplicate Key",
			action:  goodAction,
			mapKeys: []string{key.String()},
			err:     true,
		},
		{
			name:   "Success",
			action: goodAction,
		},
	}

	for _, test := range tests {
		ctx := context.Background()
		set := getKeySet(ctx)
		set.Add(test.mapKeys...)
		ctx = context.WithValue(ctx, keysSet{}, set)
		a := test.action()
		gotValidator, err := a.validate(ctx)
		switch {
		case test.err && err == nil:
			t.Errorf("TestActionValidate(%s): got err == nil, want err != nil", test.name)
			continue
		case !test.err && err != nil:
			t.Errorf("TestActionValidate(%s): got err == %v, want err == nil", test.name, err)
			continue
		case err != nil:
			continue
		}

		if len(gotValidator) != 0 {
			t.Errorf("TestActionValidate(%s): got validator != nil, want validator == nil", test.name)
		}
	}
}
