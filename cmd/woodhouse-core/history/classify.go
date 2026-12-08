package history

import (
	"math"
	"strconv"
	"strings"

	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	"github.com/jimjibone/woodhouse-api/schema"
	"github.com/jimjibone/woodhouse-api/values"
)

// maxStateLen bounds a recorded state value. State values are short (bools,
// enum options), but a text attribute is open ended.
const maxStateLen = 512

// Classifier decides how each attribute is recorded, from the service schema's
// history hints.
type Classifier struct {
	schema *schema.Schema
}

// NewClassifier returns a classifier for the embedded service schema.
func NewClassifier() *Classifier {
	return &Classifier{schema: schema.MustLoad()}
}

// attrClass is how one attribute is recorded.
type attrClass struct {
	kind clientsapi.HistorySeriesKind
	unit clientsapi.Unit
}

// valueType is the schema type of an attribute: its spec's, or when the
// update left the spec out, its value's.
func valueType(attr *clientsapi.Attribute) schema.Type {
	switch attr.GetSpec().GetKind().(type) {
	case *clientsapi.Spec_Bool:
		return schema.TypeBool
	case *clientsapi.Spec_Int:
		return schema.TypeInt
	case *clientsapi.Spec_Float:
		return schema.TypeFloat
	case *clientsapi.Spec_Text:
		return schema.TypeText
	case *clientsapi.Spec_Duration:
		return schema.TypeDuration
	case *clientsapi.Spec_Time:
		return schema.TypeTime
	case *clientsapi.Spec_Color:
		return schema.TypeColor
	case *clientsapi.Spec_Enum:
		return schema.TypeEnum
	case *clientsapi.Spec_Image:
		return schema.TypeImage
	case *clientsapi.Spec_List:
		return schema.TypeList
	case *clientsapi.Spec_Struct:
		return schema.TypeStruct
	}
	return schema.Type(values.Kind(attr.GetValue()))
}

// unitOf is the unit of an attribute's spec. Durations are recorded as
// seconds.
func unitOf(spec *clientsapi.Spec) clientsapi.Unit {
	switch kind := spec.GetKind().(type) {
	case *clientsapi.Spec_Int:
		return kind.Int.GetUnit()
	case *clientsapi.Spec_Float:
		return kind.Float.GetUnit()
	case *clientsapi.Spec_Duration:
		return clientsapi.Unit_UNIT_SECONDS
	}
	return clientsapi.Unit_UNIT_UNDEFINED
}

// Classify says how an attribute of a service is recorded. The schema's hint
// wins; attributes it does not describe (open services such as generic, or
// ones from a newer bridge) follow the default for their type.
func (c *Classifier) Classify(typ clientsapi.Service_ServiceType, attr *clientsapi.Attribute) (attrClass, bool) {
	vt := valueType(attr)
	hist := schema.DefaultHistory(vt)
	if srv := c.schema.Service(strings.ToLower(typ.String())); srv != nil {
		if field := srv.Attribute(attr.GetId()); field != nil {
			hist = field.HistoryKind()
		}
	}

	var kind clientsapi.HistorySeriesKind
	switch hist {
	case schema.HistorySample:
		kind = clientsapi.HistorySeriesKind_HISTORY_SERIES_KIND_SAMPLE
	case schema.HistoryCounter:
		kind = clientsapi.HistorySeriesKind_HISTORY_SERIES_KIND_COUNTER
	case schema.HistoryState:
		kind = clientsapi.HistorySeriesKind_HISTORY_SERIES_KIND_STATE
	default:
		return attrClass{}, false
	}
	class := attrClass{kind: kind}
	if kind != clientsapi.HistorySeriesKind_HISTORY_SERIES_KIND_STATE {
		class.unit = unitOf(attr.GetSpec())
	}
	return class, true
}

// numeric reads a value as a number: ints and floats as they are, durations
// as seconds. NaN and infinities are rejected, as SQLite stores them as NULL.
func numeric(v *clientsapi.Value) (float64, bool) {
	var f float64
	switch kind := v.GetKind().(type) {
	case *clientsapi.Value_Int:
		f = float64(kind.Int)
	case *clientsapi.Value_Float:
		f = kind.Float
	case *clientsapi.Value_Duration:
		f = float64(kind.Duration) / 1000
	default:
		return 0, false
	}
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return 0, false
	}
	return f, true
}

// stateText reads a value as a state: "true" or "false" for bools, the option
// for enums, the text, and numbers in decimal.
func stateText(v *clientsapi.Value) (string, bool) {
	var s string
	switch kind := v.GetKind().(type) {
	case *clientsapi.Value_Bool:
		s = strconv.FormatBool(kind.Bool)
	case *clientsapi.Value_Enum:
		s = kind.Enum
	case *clientsapi.Value_Text:
		s = kind.Text
	case *clientsapi.Value_Int:
		s = strconv.FormatInt(kind.Int, 10)
	case *clientsapi.Value_Duration:
		s = strconv.FormatInt(kind.Duration, 10)
	case *clientsapi.Value_Float:
		if math.IsNaN(kind.Float) || math.IsInf(kind.Float, 0) {
			return "", false
		}
		s = strconv.FormatFloat(kind.Float, 'g', -1, 64)
	default:
		return "", false
	}
	if len(s) > maxStateLen {
		// Cut at a byte count may split a character, which would make the
		// value unmarshalable in a response.
		s = strings.ToValidUTF8(s[:maxStateLen], "")
	}
	return s, true
}
