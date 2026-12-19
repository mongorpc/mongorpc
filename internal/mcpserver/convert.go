package mcpserver

import (
	"encoding/base64"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	mongorpcv1 "github.com/mongorpc/mongorpc/gen/mongorpc/v1"
)

// forbiddenOperators run server-side JavaScript. They are refused in
// anything an agent sends, whatever the security rules say, because a
// prompt-injected agent could otherwise execute arbitrary code in MongoDB.
var forbiddenOperators = map[string]bool{
	"$where":       true,
	"$function":    true,
	"$accumulator": true,
}

// toValue converts a decoded JSON value into a MongoRPC Value.
//
// Integral numbers become int32 or int64; other numbers become doubles.
// Objects of the form {"$oid": "<24 hex chars>"} become ObjectIds, as in
// MongoDB Extended JSON.
func toValue(v any) (*mongorpcv1.Value, error) {
	switch x := v.(type) {
	case nil:
		return &mongorpcv1.Value{ValueType: &mongorpcv1.Value_NullValue{}}, nil
	case bool:
		return &mongorpcv1.Value{ValueType: &mongorpcv1.Value_BooleanValue{BooleanValue: x}}, nil
	case string:
		return &mongorpcv1.Value{ValueType: &mongorpcv1.Value_StringValue{StringValue: x}}, nil
	case float64:
		return numberValue(x), nil
	case int:
		return numberValue(float64(x)), nil
	case int64:
		return &mongorpcv1.Value{ValueType: &mongorpcv1.Value_Int64Value{Int64Value: x}}, nil
	case []any:
		arr := &mongorpcv1.ArrayValue{Values: make([]*mongorpcv1.Value, 0, len(x))}
		for i, item := range x {
			iv, err := toValue(item)
			if err != nil {
				return nil, fmt.Errorf("[%d]: %w", i, err)
			}
			arr.Values = append(arr.Values, iv)
		}
		return &mongorpcv1.Value{ValueType: &mongorpcv1.Value_ArrayValue{ArrayValue: arr}}, nil
	case map[string]any:
		if oid, ok := objectID(x); ok {
			return &mongorpcv1.Value{ValueType: &mongorpcv1.Value_ObjectIdValue{ObjectIdValue: &mongorpcv1.ObjectId{Hex: oid}}}, nil
		}
		m, err := toMapValue(x)
		if err != nil {
			return nil, err
		}
		return &mongorpcv1.Value{ValueType: &mongorpcv1.Value_MapValue{MapValue: m}}, nil
	default:
		return nil, fmt.Errorf("unsupported JSON value of type %T", v)
	}
}

// toMapValue converts a JSON object into a MapValue, refusing operators
// that run JavaScript at any depth.
func toMapValue(obj map[string]any) (*mongorpcv1.MapValue, error) {
	m := &mongorpcv1.MapValue{Fields: make(map[string]*mongorpcv1.Value, len(obj))}
	for k, item := range obj {
		if forbiddenOperators[k] {
			return nil, fmt.Errorf("operator %s is not allowed", k)
		}
		iv, err := toValue(item)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", k, err)
		}
		m.Fields[k] = iv
	}
	return m, nil
}

func numberValue(f float64) *mongorpcv1.Value {
	if f == math.Trunc(f) && !math.IsInf(f, 0) && math.Abs(f) <= 1<<53 {
		if f >= math.MinInt32 && f <= math.MaxInt32 {
			return &mongorpcv1.Value{ValueType: &mongorpcv1.Value_Int32Value{Int32Value: int32(f)}}
		}
		return &mongorpcv1.Value{ValueType: &mongorpcv1.Value_Int64Value{Int64Value: int64(f)}}
	}
	return &mongorpcv1.Value{ValueType: &mongorpcv1.Value_DoubleValue{DoubleValue: f}}
}

func objectID(obj map[string]any) (string, bool) {
	if len(obj) != 1 {
		return "", false
	}
	hex, ok := obj["$oid"].(string)
	if !ok || len(hex) != 24 {
		return "", false
	}
	for _, r := range hex {
		if !strings.ContainsRune("0123456789abcdefABCDEF", r) {
			return "", false
		}
	}
	return strings.ToLower(hex), true
}

// toFilter converts a MongoDB query document into a raw MongoRPC filter.
func toFilter(obj map[string]any) (*mongorpcv1.Filter, error) {
	if len(obj) == 0 {
		return nil, nil
	}
	m, err := toMapValue(obj)
	if err != nil {
		return nil, fmt.Errorf("filter: %w", err)
	}
	return &mongorpcv1.Filter{FilterType: &mongorpcv1.Filter_Raw{Raw: m}}, nil
}

// toDocument converts a JSON object into a MongoRPC Document.
func toDocument(obj map[string]any) (*mongorpcv1.Document, error) {
	m, err := toMapValue(obj)
	if err != nil {
		return nil, err
	}
	doc := &mongorpcv1.Document{Fields: m.Fields}
	if id := m.Fields["_id"].GetObjectIdValue(); id != nil {
		doc.Id = id
	}
	return doc, nil
}

// toSort converts a MongoDB sort document ({"field": 1, "other": -1})
// into sort orders. Keys are applied in alphabetical order because JSON
// objects carry no order once decoded; use an aggregate pipeline with
// several $sort stages when order between keys matters.
func toSort(obj map[string]any) ([]*mongorpcv1.SortOrder, error) {
	keys := make([]string, 0, len(obj))
	for k := range obj {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]*mongorpcv1.SortOrder, 0, len(keys))
	for _, k := range keys {
		dir, ok := obj[k].(float64)
		if !ok || (dir != 1 && dir != -1) {
			return nil, fmt.Errorf("sort direction for %q must be 1 or -1", k)
		}
		d := mongorpcv1.SortDirection_ASCENDING
		if dir == -1 {
			d = mongorpcv1.SortDirection_DESCENDING
		}
		out = append(out, &mongorpcv1.SortOrder{Field: k, Direction: d})
	}
	return out, nil
}

// toUpdate converts a MongoDB update document into update operators.
// $set, $unset and $inc are supported.
func toUpdate(obj map[string]any) (*mongorpcv1.UpdateSpec, error) {
	if len(obj) == 0 {
		return nil, fmt.Errorf("update must not be empty")
	}
	ops := &mongorpcv1.UpdateOperators{}
	for op, arg := range obj {
		switch op {
		case "$set", "$inc":
			fields, ok := arg.(map[string]any)
			if !ok {
				return nil, fmt.Errorf("%s takes an object", op)
			}
			m, err := toMapValue(fields)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", op, err)
			}
			if op == "$set" {
				ops.Set = m.Fields
			} else {
				ops.Inc = m.Fields
			}
		case "$unset":
			switch u := arg.(type) {
			case map[string]any:
				for k := range u {
					ops.Unset = append(ops.Unset, k)
				}
				sort.Strings(ops.Unset)
			case []any:
				for _, f := range u {
					s, ok := f.(string)
					if !ok {
						return nil, fmt.Errorf("$unset fields must be strings")
					}
					ops.Unset = append(ops.Unset, s)
				}
			default:
				return nil, fmt.Errorf("$unset takes an object or an array of field names")
			}
		default:
			return nil, fmt.Errorf("update operator %q is not supported (use $set, $unset or $inc)", op)
		}
	}
	return &mongorpcv1.UpdateSpec{UpdateType: &mongorpcv1.UpdateSpec_Operators{Operators: ops}}, nil
}

// toPipeline converts MongoDB aggregation stages into pipeline stages.
//
// $match, $sort, $limit, $skip, $count and $sample map onto typed stages,
// which security rules can scope to the pipeline's collection. Any other
// stage is sent as a raw stage, which the rules treat as an admin
// operation because its effects cannot be checked per collection.
func toPipeline(stages []map[string]any) ([]*mongorpcv1.PipelineStage, error) {
	out := make([]*mongorpcv1.PipelineStage, 0, len(stages))
	for i, st := range stages {
		if len(st) != 1 {
			return nil, fmt.Errorf("stage %d must have exactly one key", i)
		}
		for name, arg := range st {
			ps, err := toStage(name, arg)
			if err != nil {
				return nil, fmt.Errorf("stage %d (%s): %w", i, name, err)
			}
			out = append(out, ps)
		}
	}
	return out, nil
}

func toStage(name string, arg any) (*mongorpcv1.PipelineStage, error) {
	switch name {
	case "$match":
		obj, ok := arg.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("takes an object")
		}
		f, err := toFilter(obj)
		if err != nil {
			return nil, err
		}
		if f == nil {
			f = &mongorpcv1.Filter{FilterType: &mongorpcv1.Filter_Raw{Raw: &mongorpcv1.MapValue{}}}
		}
		return &mongorpcv1.PipelineStage{StageType: &mongorpcv1.PipelineStage_Match{Match: &mongorpcv1.MatchStage{Filter: f}}}, nil
	case "$sort":
		obj, ok := arg.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("takes an object")
		}
		s, err := toSort(obj)
		if err != nil {
			return nil, err
		}
		return &mongorpcv1.PipelineStage{StageType: &mongorpcv1.PipelineStage_Sort{Sort: &mongorpcv1.SortStage{Sort: s}}}, nil
	case "$limit", "$skip":
		n, ok := arg.(float64)
		if !ok || n < 0 || n != math.Trunc(n) {
			return nil, fmt.Errorf("takes a non-negative integer")
		}
		if name == "$limit" {
			return &mongorpcv1.PipelineStage{StageType: &mongorpcv1.PipelineStage_Limit{Limit: &mongorpcv1.LimitStage{Limit: int64(n)}}}, nil
		}
		return &mongorpcv1.PipelineStage{StageType: &mongorpcv1.PipelineStage_Skip{Skip: &mongorpcv1.SkipStage{Skip: int64(n)}}}, nil
	case "$count":
		field, ok := arg.(string)
		if !ok || field == "" {
			return nil, fmt.Errorf("takes a field name")
		}
		return &mongorpcv1.PipelineStage{StageType: &mongorpcv1.PipelineStage_Count{Count: &mongorpcv1.CountStage{Field: field}}}, nil
	case "$sample":
		obj, ok := arg.(map[string]any)
		size, _ := obj["size"].(float64)
		if !ok || len(obj) != 1 || size <= 0 || size != math.Trunc(size) {
			return nil, fmt.Errorf("takes {\"size\": <positive integer>}")
		}
		return &mongorpcv1.PipelineStage{StageType: &mongorpcv1.PipelineStage_Sample{Sample: &mongorpcv1.SampleStage{Size: int64(size)}}}, nil
	}
	if forbiddenOperators[name] {
		return nil, fmt.Errorf("operator %s is not allowed", name)
	}
	raw, err := toMapValue(map[string]any{name: arg})
	if err != nil {
		return nil, err
	}
	return &mongorpcv1.PipelineStage{StageType: &mongorpcv1.PipelineStage_Raw{Raw: raw}}, nil
}

// fromDocument converts a MongoRPC Document into a JSON object.
func fromDocument(doc *mongorpcv1.Document) map[string]any {
	out := make(map[string]any, len(doc.GetFields()))
	for k, v := range doc.GetFields() {
		out[k] = fromValue(v)
	}
	if _, ok := out["_id"]; !ok && doc.GetId().GetHex() != "" {
		out["_id"] = map[string]any{"$oid": doc.GetId().GetHex()}
	}
	return out
}

// fromValue converts a MongoRPC Value into JSON, using MongoDB Extended
// JSON (relaxed) wrappers for types JSON cannot express.
func fromValue(v *mongorpcv1.Value) any {
	switch x := v.GetValueType().(type) {
	case nil, *mongorpcv1.Value_NullValue:
		return nil
	case *mongorpcv1.Value_BooleanValue:
		return x.BooleanValue
	case *mongorpcv1.Value_Int32Value:
		return x.Int32Value
	case *mongorpcv1.Value_Int64Value:
		return x.Int64Value
	case *mongorpcv1.Value_DoubleValue:
		if math.IsNaN(x.DoubleValue) || math.IsInf(x.DoubleValue, 0) {
			return map[string]any{"$numberDouble": fmt.Sprint(x.DoubleValue)}
		}
		return x.DoubleValue
	case *mongorpcv1.Value_StringValue:
		return x.StringValue
	case *mongorpcv1.Value_BytesValue:
		return map[string]any{"$binary": map[string]any{"base64": base64.StdEncoding.EncodeToString(x.BytesValue), "subType": "00"}}
	case *mongorpcv1.Value_TimestampValue:
		return map[string]any{"$date": x.TimestampValue.AsTime().UTC().Format(time.RFC3339Nano)}
	case *mongorpcv1.Value_ObjectIdValue:
		return map[string]any{"$oid": x.ObjectIdValue.GetHex()}
	case *mongorpcv1.Value_ArrayValue:
		arr := make([]any, 0, len(x.ArrayValue.GetValues()))
		for _, item := range x.ArrayValue.GetValues() {
			arr = append(arr, fromValue(item))
		}
		return arr
	case *mongorpcv1.Value_MapValue:
		m := make(map[string]any, len(x.MapValue.GetFields()))
		for k, item := range x.MapValue.GetFields() {
			m[k] = fromValue(item)
		}
		return m
	case *mongorpcv1.Value_GeoPointValue:
		return map[string]any{"type": "Point", "coordinates": []float64{x.GeoPointValue.GetLongitude(), x.GeoPointValue.GetLatitude()}}
	case *mongorpcv1.Value_ReferenceValue:
		return map[string]any{"$ref": x.ReferenceValue.GetCollection(), "$id": map[string]any{"$oid": x.ReferenceValue.GetId().GetHex()}, "$db": x.ReferenceValue.GetDatabase()}
	case *mongorpcv1.Value_RegexValue:
		return map[string]any{"$regularExpression": map[string]any{"pattern": x.RegexValue.GetPattern(), "options": x.RegexValue.GetOptions()}}
	case *mongorpcv1.Value_JavascriptValue:
		return map[string]any{"$code": x.JavascriptValue.GetCode()}
	case *mongorpcv1.Value_Decimal128Value:
		return map[string]any{"$numberDecimal": x.Decimal128Value.GetValue()}
	case *mongorpcv1.Value_UuidValue:
		return map[string]any{"$uuid": x.UuidValue.GetValue()}
	case *mongorpcv1.Value_MinKeyValue:
		return map[string]any{"$minKey": 1}
	case *mongorpcv1.Value_MaxKeyValue:
		return map[string]any{"$maxKey": 1}
	}
	return nil
}
