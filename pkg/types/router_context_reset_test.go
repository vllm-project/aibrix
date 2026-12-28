/*
Copyright 2024 The Aibrix Team.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

	http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package types

import (
	"context"
	"reflect"
	"testing"
	"time"
	"unsafe"

	"go.opentelemetry.io/otel/trace"
)

// resetPreserved names the RoutingContext fields that reset deliberately does
// not clear, by field path, with the reason. Every other field, including any
// added later, must be cleared by reset.
var resetPreserved = map[string]string{
	"lifecycle.statsMu": "a mutex reused across pool tenants; it is never held when a context is released",
	"prediction":        "the allocation is kept for the next request that attaches a predictor and reset clears its contents, see TestOutputPredictionAllocatedLazilyAndKeptAcrossReset",
}

type resetProbeKey struct{}

var (
	contextType = reflect.TypeOf((*context.Context)(nil)).Elem()
	spanType    = reflect.TypeOf((*trace.Span)(nil)).Elem()
	timeType    = reflect.TypeOf(time.Time{})
	anyType     = reflect.TypeOf((*any)(nil)).Elem()
	probeTime   = time.Unix(1, 0)
)

// fieldProbe is one RoutingContext field that was filled with a recognizable
// value before reset.
type fieldProbe struct {
	path string
	// leaked reports whether the field still holds the value written before reset.
	leaked func() bool
}

// TestRoutingContextResetClearsEveryField fills every field of a RoutingContext
// with a recognizable value, calls reset, and fails for each field that still
// holds that value. RoutingContext is pooled, so a field reset forgets hands the
// previous request's data to the next request. A new field is covered the moment
// it is added; one that must survive reuse belongs in resetPreserved, with the
// reason.
func TestRoutingContextResetClearsEveryField(t *testing.T) {
	// reset takes a different path for an empty user, so cover both.
	for _, user := range []string{"user", ""} {
		t.Run("user="+user, func(t *testing.T) {
			rc := NewRoutingContext(context.Background(), "algorithm", "model", "message", "rid", user)

			var probes []fieldProbe
			seen := map[string]bool{}
			probeStruct(t, reflect.ValueOf(rc).Elem(), "", &probes, seen)

			for path := range resetPreserved {
				if !seen[path] {
					t.Errorf("resetPreserved lists %q, which is not a field of RoutingContext", path)
				}
			}
			if len(probes) < 30 {
				t.Fatalf("filled only %d fields; the field walk is broken", len(probes))
			}

			rc.reset(context.Background(), "algorithm", "model", "message", "rid", user)

			for _, p := range probes {
				if p.leaked() {
					t.Errorf("RoutingContext.%s still holds its pre-reset value: clear it in reset, or list it in resetPreserved with the reason it must survive reuse", p.path)
				}
			}
		})
	}
}

// probeStruct fills every field of the struct v, recursing into nested structs
// other than time.Time and the sync/atomic types, which are filled as one value.
func probeStruct(t *testing.T, v reflect.Value, prefix string, out *[]fieldProbe, seen map[string]bool) {
	t.Helper()
	typ := v.Type()
	for i := 0; i < typ.NumField(); i++ {
		name := typ.Field(i).Name
		if name == "_" {
			continue
		}
		path := name
		if prefix != "" {
			path = prefix + "." + name
		}
		if _, ok := resetPreserved[path]; ok {
			seen[path] = true
			continue
		}
		// Reach the field through its address so an unexported field is settable.
		field := v.Field(i)
		field = reflect.NewAt(field.Type(), unsafe.Pointer(field.UnsafeAddr())).Elem()

		switch {
		case field.Type().PkgPath() == "sync/atomic":
			*out = append(*out, fieldProbe{path, probeAtomic(t, path, field)})
		case field.Type() != timeType && field.Kind() == reflect.Struct:
			probeStruct(t, field, path, out, seen)
		default:
			*out = append(*out, fieldProbe{path, probeValue(t, path, field)})
		}
	}
}

// probeAtomic fills an atomic through its own Store and reads it back through Load.
func probeAtomic(t *testing.T, path string, field reflect.Value) func() bool {
	t.Helper()
	store, load := field.Addr().MethodByName("Store"), field.Addr().MethodByName("Load")
	if !store.IsValid() || !load.IsValid() {
		t.Fatalf("%s: %s has no Store and Load; teach probeAtomic about it", path, field.Type())
	}
	arg := reflect.New(store.Type().In(0)).Elem()
	switch arg.Kind() {
	case reflect.Pointer:
		arg.Set(reflect.New(arg.Type().Elem()))
	case reflect.Int32, reflect.Int64:
		arg.SetInt(7)
	default:
		t.Fatalf("%s: cannot fill an atomic of kind %s; teach probeAtomic about it", path, arg.Kind())
	}
	store.Call([]reflect.Value{arg})
	want := arg.Interface()
	return func() bool { return load.Call(nil)[0].Interface() == want }
}

// probeValue fills a non-atomic field with a value reset would never write.
func probeValue(t *testing.T, path string, field reflect.Value) func() bool {
	t.Helper()
	typ := field.Type()
	if typ == timeType {
		field.Set(reflect.ValueOf(probeTime))
		return func() bool { return field.Interface().(time.Time).Equal(probeTime) }
	}
	switch field.Kind() {
	case reflect.String:
		field.SetString("dirty")
		return func() bool { return field.String() == "dirty" }
	case reflect.Bool:
		field.SetBool(true)
		return field.Bool
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		// SetInt truncates to the field's width, so the value must fit an int8:
		// a larger one reads back changed, the comparison below never matches,
		// and a field reset forgot to clear would pass unnoticed.
		field.SetInt(100)
		return func() bool { return field.Int() == 100 }
	case reflect.Slice:
		field.Set(reflect.MakeSlice(typ, 1, 1))
		return func() bool { return field.Len() > 0 }
	case reflect.Map:
		m := reflect.MakeMap(typ)
		m.SetMapIndex(reflect.Zero(typ.Key()), reflect.Zero(typ.Elem()))
		field.Set(m)
		return func() bool { return field.Len() > 0 }
	case reflect.Pointer:
		p := reflect.New(typ.Elem())
		field.Set(p)
		return func() bool { return field.Pointer() == p.Pointer() }
	case reflect.Chan:
		c := reflect.MakeChan(typ, 0)
		field.Set(c)
		return func() bool { return field.Pointer() == c.Pointer() }
	case reflect.Func:
		field.Set(reflect.MakeFunc(typ, func([]reflect.Value) []reflect.Value {
			zeros := make([]reflect.Value, typ.NumOut())
			for i := range zeros {
				zeros[i] = reflect.Zero(typ.Out(i))
			}
			return zeros
		}))
		return func() bool { return !field.IsNil() }
	case reflect.Interface:
		var probe any
		switch typ {
		case contextType:
			probe = context.WithValue(context.Background(), resetProbeKey{}, "dirty")
		case spanType:
			probe = trace.SpanFromContext(context.Background())
		case anyType:
			probe = "dirty"
		default:
			t.Fatalf("%s: no probe value for interface %s; add one to probeValue", path, typ)
		}
		field.Set(reflect.ValueOf(probe))
		return func() bool { return !field.IsNil() && reflect.DeepEqual(field.Interface(), probe) }
	}
	t.Fatalf("%s: cannot fill a field of kind %s; teach probeValue about it", path, field.Kind())
	return nil
}
