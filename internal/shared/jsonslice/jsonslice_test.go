package jsonslice

import (
	"reflect"
	"testing"
)

func TestStringsValueAndScan(t *testing.T) {
	value, err := (Strings{"alpha", "beta"}).Value()
	if err != nil {
		t.Fatalf("encode strings: %v", err)
	}
	var decoded Strings
	if err := decoded.Scan(value); err != nil {
		t.Fatalf("scan strings: %v", err)
	}
	if !reflect.DeepEqual(decoded, Strings{"alpha", "beta"}) {
		t.Fatalf("unexpected strings: %#v", decoded)
	}
	if err := decoded.Scan(nil); err != nil || decoded == nil || len(decoded) != 0 {
		t.Fatalf("nil scan must yield an empty non-nil slice: %#v err=%v", decoded, err)
	}
}

func TestUintsValueAndScan(t *testing.T) {
	value, err := (Uints{1, 2}).Value()
	if err != nil {
		t.Fatalf("encode uints: %v", err)
	}
	var decoded Uints
	if err := decoded.Scan(value); err != nil {
		t.Fatalf("scan uints: %v", err)
	}
	if !reflect.DeepEqual(decoded, Uints{1, 2}) {
		t.Fatalf("unexpected uints: %#v", decoded)
	}
}

func TestStringsScanAcceptsTextColumn(t *testing.T) {
	var items Strings
	if err := items.Scan(`["order","wallet"]`); err != nil {
		t.Fatalf("scan text strings: %v", err)
	}
	if !reflect.DeepEqual(items, Strings{"order", "wallet"}) {
		t.Fatalf("unexpected decoded strings: %#v", items)
	}
	if err := items.Scan(123); err == nil {
		t.Fatal("unsupported source type must surface an error")
	}
}
