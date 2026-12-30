package cli

import (
	"fmt"
	"reflect"
	"strings"
	"unicode"
)

// What leaves the server passes through show. Every field of an answer that
// holds a value says with a show tag whether it stays under --hide-names; one
// without a tag is hidden, and a test asks for the decision.

func showOut[T any](v T, hide bool) T {
	c := reflect.New(reflect.TypeOf(&v).Elem()).Elem()
	c.Set(reflect.ValueOf(&v).Elem())
	show(c, hide)
	return c.Interface().(T)
}

// show works on v in place but copies what v only points to: a result is kept
// and shown again.
func show(v reflect.Value, hide bool) {
	switch v.Kind() {
	case reflect.String:
		v.SetString(visible(v.String()))
	case reflect.Pointer, reflect.Interface:
		if v.IsNil() {
			return
		}
		c := reflect.New(v.Elem().Type()).Elem()
		c.Set(v.Elem())
		show(c, hide)
		if v.Kind() == reflect.Pointer {
			c = c.Addr()
		}
		v.Set(c)
	case reflect.Slice:
		if v.IsNil() {
			return
		}
		c := reflect.MakeSlice(v.Type(), v.Len(), v.Len())
		reflect.Copy(c, v)
		for i := range c.Len() {
			show(c.Index(i), hide)
		}
		v.Set(c)
	case reflect.Map:
		if v.IsNil() {
			return
		}
		c := reflect.MakeMapWithSize(v.Type(), v.Len())
		for it := v.MapRange(); it.Next(); {
			key, e := reflect.New(v.Type().Key()).Elem(), reflect.New(v.Type().Elem()).Elem()
			key.Set(it.Key())
			e.Set(it.Value())
			show(key, hide)
			show(e, hide)
			c.SetMapIndex(key, e)
		}
		v.Set(c)
	case reflect.Struct:
		t := v.Type()
		for i := range t.NumField() {
			f := t.Field(i)
			if !f.IsExported() { // not in the answer either
				continue
			}
			if hide && holdsValue(f.Type) && f.Tag.Get("show") != "yes" {
				v.Field(i).SetZero()
				continue
			}
			show(v.Field(i), hide)
		}
	}
}

// holdsValue tells a field that is an answer itself from one whose type has
// fields that decide for themselves.
func holdsValue(t reflect.Type) bool {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice {
		t = t.Elem()
	}
	return t.Kind() != reflect.Struct && t.Kind() != reflect.Interface
}

// visible writes out the characters that change how a text looks without being
// seen: a name must not read other than it is.
func visible(s string) string {
	if strings.IndexFunc(s, unseen) < 0 {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		if unseen(r) {
			fmt.Fprintf(&b, "‹U+%04X›", r)
		} else {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func unseen(r rune) bool {
	switch r {
	case '\n', '\t':
		return false
	case 0x115F, 0x1160, 0x2028, 0x2029, 0x2800, 0x3164, 0xFFA0:
		return true
	}
	return unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Variation_Selector, r)
}
