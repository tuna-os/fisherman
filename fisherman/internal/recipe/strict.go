package recipe

import (
	"bytes"
	"encoding/json"
	"fmt"
	"reflect"
	"sort"
	"strings"
)

// UnknownFields returns one Problem (CodeRecipeUnknownField) for every key in
// the recipe JSON that the Recipe type does not have, at any depth, in
// document-independent sorted order. Field is the JSON path of the key:
// "encrypton", "user.pasword", "customMounts[0].fs".
//
// encoding/json drops a key it does not know. For a recipe that is a
// fail-open: a misspelt "encryption" installs unencrypted, and a field a
// newer frontend sends to an older fisherman is ignored, while the user saw
// it on the confirm page. The install and the full `validate` therefore
// refuse such a recipe; `validate --partial` does not run this (a page sends
// a fragment, and may be ahead of the backend it asks).
//
// Key matching follows encoding/json, which is case-insensitive: a key is
// unknown exactly when the decoder would drop it. Data that is not a JSON
// object, or does not parse, yields nil; Parse reports that.
func UnknownFields(data []byte) []Problem {
	if !json.Valid(data) {
		return nil
	}
	var ps []Problem
	unknownIn([]json.RawMessage{data}, reflect.TypeOf(Recipe{}), "", &ps)
	return ps
}

// unknownIn checks every value the recipe gives for one path. There is more
// than one when a key is duplicated: the decoder applies each occurrence, so
// each is checked, and a key is still reported once per path.
func unknownIn(values []json.RawMessage, t reflect.Type, path string, ps *[]Problem) {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if kind := t.Kind(); kind == reflect.Struct {
		members := map[string][]json.RawMessage{}
		for _, v := range values {
			addMembers(members, v)
		}
		fields := jsonFields(t)
		keys := make([]string, 0, len(members))
		for k := range members {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			p := k
			if path != "" {
				p = path + "." + k
			}
			ft, ok := lookupField(fields, k)
			if !ok {
				*ps = append(*ps, Problem{p, CodeRecipeUnknownField,
					fmt.Sprintf("unknown recipe field %q: this fisherman does not know it, and would ignore it", p)})
				continue
			}
			unknownIn(members[k], ft, p, ps)
		}
	} else if kind == reflect.Slice || kind == reflect.Array {
		var elems [][]json.RawMessage // elems[i] holds every value at index i
		for _, v := range values {
			var arr []json.RawMessage
			if err := json.Unmarshal(v, &arr); err != nil {
				continue // not an array: Parse reports that
			}
			for i, el := range arr {
				if i == len(elems) {
					elems = append(elems, nil)
				}
				elems[i] = append(elems[i], el)
			}
		}
		for i, el := range elems {
			unknownIn(el, t.Elem(), fmt.Sprintf("%s[%d]", path, i), ps)
		}
	}
}

// addMembers adds every member of the JSON object data to members, keeping
// each occurrence of a duplicated key, which unmarshalling into a map would
// not. Data that is not an object adds nothing. data must be valid JSON.
func addMembers(members map[string][]json.RawMessage, data json.RawMessage) {
	dec := json.NewDecoder(bytes.NewReader(data))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return
	}
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return
		}
		key, ok := tok.(string)
		var v json.RawMessage
		if !ok || dec.Decode(&v) != nil {
			return
		}
		members[key] = append(members[key], v)
	}
}

// jsonFields maps the JSON name of each exported field of struct type t to
// the field's type.
func jsonFields(t reflect.Type) map[string]reflect.Type {
	fields := make(map[string]reflect.Type, t.NumField())
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if !f.IsExported() {
			continue
		}
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "-" {
			continue
		}
		if name == "" {
			name = f.Name
		}
		fields[name] = f.Type
	}
	return fields
}

func lookupField(fields map[string]reflect.Type, key string) (reflect.Type, bool) {
	if t, ok := fields[key]; ok {
		return t, true
	}
	for name, t := range fields {
		if strings.EqualFold(name, key) {
			return t, true
		}
	}
	return nil, false
}
