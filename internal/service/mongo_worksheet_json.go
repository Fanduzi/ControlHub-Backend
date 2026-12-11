package service

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.mongodb.org/mongo-driver/v2/bson"
)

var mongoOIDText = regexp.MustCompile(`^[0-9a-fA-F]{24}$`)

// ---- strict JSON value model ---------------------------------------------

type mongoJSONKind int

const (
	mongoJSONNull mongoJSONKind = iota
	mongoJSONBool
	mongoJSONNumber
	mongoJSONString
	mongoJSONArray
	mongoJSONObject
)

type mongoJSONEntry struct {
	key   string
	value mongoJSONValue
}

type mongoJSONValue struct {
	kind mongoJSONKind
	b    bool
	num  json.Number
	s    string
	arr  []mongoJSONValue
	obj  []mongoJSONEntry
}

const mongoJSONMaxDepth = 8

// mongoReadJSON decodes one strict JSON value from the token stream: objects
// preserve entry order, duplicate keys are refused, and numbers stay exact.
func mongoReadJSON(d *json.Decoder, depth int) (mongoJSONValue, error) {
	if depth > mongoJSONMaxDepth {
		return mongoJSONValue{}, ErrQueryValidationFailed
	}
	tok, err := d.Token()
	if err != nil {
		return mongoJSONValue{}, ErrQueryValidationFailed
	}
	switch t := tok.(type) {
	case nil:
		return mongoJSONValue{kind: mongoJSONNull}, nil
	case bool:
		return mongoJSONValue{kind: mongoJSONBool, b: t}, nil
	case string:
		return mongoJSONValue{kind: mongoJSONString, s: t}, nil
	case json.Number:
		return mongoJSONValue{kind: mongoJSONNumber, num: t}, nil
	case json.Delim:
		switch t {
		case '[':
			var arr []mongoJSONValue
			for d.More() {
				item, err := mongoReadJSON(d, depth+1)
				if err != nil {
					return mongoJSONValue{}, err
				}
				arr = append(arr, item)
			}
			if end, err := d.Token(); err != nil || end != json.Delim(']') {
				return mongoJSONValue{}, ErrQueryValidationFailed
			}
			return mongoJSONValue{kind: mongoJSONArray, arr: arr}, nil
		case '{':
			var obj []mongoJSONEntry
			seen := map[string]bool{}
			for d.More() {
				keyTok, err := d.Token()
				if err != nil {
					return mongoJSONValue{}, ErrQueryValidationFailed
				}
				key, ok := keyTok.(string)
				if !ok || seen[key] {
					return mongoJSONValue{}, ErrQueryValidationFailed
				}
				seen[key] = true
				value, err := mongoReadJSON(d, depth+1)
				if err != nil {
					return mongoJSONValue{}, err
				}
				obj = append(obj, mongoJSONEntry{key: key, value: value})
			}
			if end, err := d.Token(); err != nil || end != json.Delim('}') {
				return mongoJSONValue{}, ErrQueryValidationFailed
			}
			return mongoJSONValue{kind: mongoJSONObject, obj: obj}, nil
		}
	}
	return mongoJSONValue{}, ErrQueryValidationFailed
}

func mongoReadArrayArg(s string) (mongoJSONValue, string, error) {
	var none mongoJSONValue
	decoder := json.NewDecoder(strings.NewReader(s))
	decoder.UseNumber()
	value, err := mongoReadJSON(decoder, 0)
	if err != nil || value.kind != mongoJSONArray {
		return none, "", ErrQueryValidationFailed
	}
	return value, s[decoder.InputOffset():], nil
}

// mongoReadObjectArg decodes one strict JSON object at the head of s and
// returns the remaining bytes so the caller owns separator handling.
func mongoReadObjectArg(s string) (mongoJSONValue, string, error) {
	var none mongoJSONValue
	decoder := json.NewDecoder(strings.NewReader(s))
	decoder.UseNumber()
	value, err := mongoReadJSON(decoder, 0)
	if err != nil || value.kind != mongoJSONObject {
		return none, "", ErrQueryValidationFailed
	}
	return value, s[decoder.InputOffset():], nil
}

// ---- scalar conversion ----------------------------------------------------

// mongoScalar turns one accepted JSON scalar (or EJSON wrapper object) into a
// BSON value for the filter document.
func mongoScalar(v mongoJSONValue) (any, error) {
	switch v.kind {
	case mongoJSONNull:
		return nil, nil
	case mongoJSONBool:
		return v.b, nil
	case mongoJSONString:
		return v.s, nil
	case mongoJSONNumber:
		if i, err := v.num.Int64(); err == nil {
			return i, nil
		}
		f, err := v.num.Float64()
		if err != nil {
			return nil, ErrQueryValidationFailed
		}
		return f, nil
	case mongoJSONObject:
		return mongoEJSON(v)
	}
	return nil, ErrQueryValidationFailed
}

// mongoEJSON accepts exactly the three supported Extended JSON wrappers as
// scalar values: {"$oid": "<24 hex>"}, {"$date": "<RFC3339>"} and
// {"$numberLong": "<int64>"}.
func mongoEJSON(v mongoJSONValue) (any, error) {
	if len(v.obj) != 1 || v.obj[0].value.kind != mongoJSONString {
		return nil, ErrQueryValidationFailed
	}
	s := v.obj[0].value.s
	switch v.obj[0].key {
	case "$oid":
		if !mongoOIDText.MatchString(s) {
			return nil, ErrQueryValidationFailed
		}
		oid, err := bson.ObjectIDFromHex(s)
		if err != nil {
			return nil, ErrQueryValidationFailed
		}
		return oid, nil
	case "$date":
		parsed, err := time.Parse(time.RFC3339, s)
		if err != nil {
			return nil, ErrQueryValidationFailed
		}
		return bson.NewDateTimeFromTime(parsed), nil
	case "$numberLong":
		i, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			return nil, ErrQueryValidationFailed
		}
		return i, nil
	}
	return nil, ErrQueryValidationFailed
}

var mongoFilterOperators = map[string]bool{"$eq": true, "$gt": true, "$gte": true, "$lt": true, "$lte": true, "$in": true}

// mongoFilterValue converts one filter field value: a scalar (equality) or an
// operator object whose keys all belong to the whitelisted comparison set.
func mongoFilterValue(v mongoJSONValue) (any, error) {
	if v.kind != mongoJSONObject {
		return mongoScalar(v)
	}
	if len(v.obj) == 0 {
		return nil, ErrQueryValidationFailed
	}
	// EJSON wrappers are single-key objects; check them before the operator
	// rule so {"$oid": ...} parses as a scalar.
	if value, err := mongoEJSON(v); err == nil {
		return value, nil
	}
	ops := bson.D{}
	for _, entry := range v.obj {
		if !mongoFilterOperators[entry.key] {
			return nil, ErrQueryValidationFailed
		}
		if entry.key == "$in" {
			if entry.value.kind != mongoJSONArray || len(entry.value.arr) < 1 || len(entry.value.arr) > 100 {
				return nil, ErrQueryValidationFailed
			}
			items := bson.A{}
			for _, item := range entry.value.arr {
				scalar, err := mongoScalar(item)
				if err != nil {
					return nil, err
				}
				items = append(items, scalar)
			}
			ops = append(ops, bson.E{Key: "$in", Value: items})
			continue
		}
		scalar, err := mongoScalar(entry.value)
		if err != nil {
			return nil, err
		}
		ops = append(ops, bson.E{Key: entry.key, Value: scalar})
	}
	return ops, nil
}

// mongoDocM normalizes a nested document value (bson.D or bson.M) to bson.M.
func mongoDocM(v any) bson.M {
	switch d := v.(type) {
	case bson.M:
		return d
	case map[string]any:
		return bson.M(d)
	case bson.D:
		m := make(bson.M, len(d))
		for _, e := range d {
			m[e.Key] = e.Value
		}
		return m
	}
	return nil
}

// ---- cell values ----------------------------------------------------------

// mongoCellValue converts a BSON field value into its result-cell form.
// The bool marks the cell truncated: invalid UTF-8 strings never surface.
func mongoCellValue(v any) (any, bool) {
	switch value := v.(type) {
	case nil:
		return nil, false
	case string:
		if !utf8.ValidString(value) {
			return nil, true
		}
		return value, false
	case bool:
		return value, false
	case int32:
		return int64(value), false
	case int64:
		if value > 1<<53-1 || value < -(1<<53-1) {
			return strconv.FormatInt(value, 10), false
		}
		return value, false
	case float64:
		return value, false
	case bson.ObjectID:
		return value.Hex(), false
	case bson.DateTime:
		return value.Time().UTC().Format(time.RFC3339Nano), false
	case bson.Decimal128:
		return value.String(), false
	default:
		raw, err := bson.MarshalExtJSON(bson.D{{Key: "v", Value: v}}, true, false)
		if err != nil {
			return nil, true
		}
		text := string(raw)
		if strings.HasPrefix(text, `{"v":`) && strings.HasSuffix(text, "}") {
			return text[len(`{"v":`) : len(text)-1], false
		}
		return nil, true
	}
}
