package workflow

import (
	"time"

	"github.com/element-of-surprise/coercion/internal/pluginjson"
	"github.com/element-of-surprise/coercion/workflow/utils/isoduration"
	"github.com/go-json-experiment/json"
	"github.com/go-json-experiment/json/jsontext"
)

type checksFields Checks

type checksJSON struct {
	*checksFields
	Delay isoduration.Duration
}

func (c *Checks) MarshalJSONTo(enc *jsontext.Encoder) error {
	if c == nil {
		return json.MarshalEncode(enc, nil)
	}
	view := checksJSON{(*checksFields)(c), isoduration.Duration(c.Delay)}
	return json.MarshalEncode(enc, view)
}

func (c *Checks) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	if dec.PeekKind() == jsontext.Null.Kind() {
		return json.UnmarshalDecode(dec, (*checksFields)(c))
	}
	view := checksJSON{(*checksFields)(c), isoduration.Duration(c.Delay)}
	if err := json.UnmarshalDecode(dec, &view); err != nil {
		return err
	}
	c.Delay = time.Duration(view.Delay)
	return nil
}

type blockFields Block

type blockJSON struct {
	*blockFields
	EntranceDelay isoduration.Duration
	ExitDelay     isoduration.Duration
}

func (b *Block) MarshalJSONTo(enc *jsontext.Encoder) error {
	if b == nil {
		return json.MarshalEncode(enc, nil)
	}
	view := blockJSON{(*blockFields)(b), isoduration.Duration(b.EntranceDelay), isoduration.Duration(b.ExitDelay)}
	return json.MarshalEncode(enc, view)
}

func (b *Block) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	if dec.PeekKind() == jsontext.Null.Kind() {
		return json.UnmarshalDecode(dec, (*blockFields)(b))
	}
	view := blockJSON{(*blockFields)(b), isoduration.Duration(b.EntranceDelay), isoduration.Duration(b.ExitDelay)}
	if err := json.UnmarshalDecode(dec, &view); err != nil {
		return err
	}
	b.EntranceDelay = time.Duration(view.EntranceDelay)
	b.ExitDelay = time.Duration(view.ExitDelay)
	return nil
}

type actionFields Action

type actionJSON struct {
	*actionFields
	Timeout isoduration.Duration
}

func (a *Action) MarshalJSONTo(enc *jsontext.Encoder) error {
	if a == nil {
		return json.MarshalEncode(enc, nil)
	}
	view := actionJSON{(*actionFields)(a), isoduration.Duration(a.Timeout)}
	return json.MarshalEncode(enc, view, pluginjson.LegacyFormatTags())
}

func (a *Action) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	if dec.PeekKind() == jsontext.Null.Kind() {
		return json.UnmarshalDecode(dec, (*actionFields)(a))
	}
	view := actionJSON{(*actionFields)(a), isoduration.Duration(a.Timeout)}
	if err := json.UnmarshalDecode(dec, &view, pluginjson.LegacyFormatTags()); err != nil {
		return err
	}
	a.Timeout = time.Duration(view.Timeout)
	return nil
}

type attemptFields Attempt

func (a Attempt) MarshalJSONTo(enc *jsontext.Encoder) error {
	return json.MarshalEncode(enc, attemptFields(a), pluginjson.LegacyFormatTags())
}

func (a *Attempt) UnmarshalJSONFrom(dec *jsontext.Decoder) error {
	return json.UnmarshalDecode(dec, (*attemptFields)(a), pluginjson.LegacyFormatTags())
}

func init() {
	// Keep supporting format tags in plugin-owned request and response types while the experimental package is used.
	json.ExperimentalGlobalSupportFormatTag(true)
}
