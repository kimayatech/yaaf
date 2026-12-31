package broker

import (
	"bufio"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestReadRESP(t *testing.T) {
	read := func(s string) (any, error) { return readRESP(bufio.NewReader(strings.NewReader(s))) }
	got, err := read("*3\r\n$2\r\nhi\r\n:7\r\n$-1\r\n")
	if want := []any{"hi", int64(7), nil}; err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, %v; want %v", got, err, want)
	}
	if got, err := read("*0\r\n"); err != nil || !reflect.DeepEqual(got, []any{}) {
		t.Fatalf("empty array: %v, %v", got, err)
	}
	// Lengths that the reply doesn't keep must fail without the memory they claim.
	for _, s := range []string{"$9000000000\r\n", "*9000000000\r\n", "*500000000\r\n:1\r\n"} {
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		if _, err := read(s); err == nil {
			t.Errorf("%q was accepted", s)
		}
		runtime.ReadMemStats(&after)
		if used := after.TotalAlloc - before.TotalAlloc; used > 1<<20 {
			t.Errorf("%q took %d bytes", s, used)
		}
	}
}
