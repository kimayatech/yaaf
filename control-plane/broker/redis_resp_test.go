package broker

import (
	"bufio"
	"reflect"
	"runtime"
	"strings"
	"testing"
)

func TestReadRESPArray(t *testing.T) {
	read := func(s string) ([]string, error) { return readRESPArray(bufio.NewReader(strings.NewReader(s))) }
	for s, want := range map[string][]string{
		"*3\r\n$10\r\npsubscribe\r\n$1\r\np\r\n:1\r\n":               {"psubscribe", "p", "1"},
		"*4\r\n$8\r\npmessage\r\n$1\r\np\r\n$1\r\nc\r\n$2\r\n{}\r\n": {"pmessage", "p", "c", "{}"},
		"*5\r\n:1\r\n:2\r\n:3\r\n$-1\r\n$0\r\n\r\n":                  {"1", "2", "3", "", ""},
	} {
		if got, err := read(s); err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%q: got %q, %v; want %q", s, got, err, want)
		}
	}
	// Broken lengths must give an error, without a panic or the memory they claim.
	for _, s := range []string{
		"*50000000\r\n",
		"*9000000000000000000\r\n",
		"*1\r\n$9000000000\r\n",
		"*1\r\n$9223372036854775807\r\n",
		"*1\r\n$99999999999999999999\r\n",
		"*1\r\n$x\r\n\r\n",
	} {
		func() {
			defer func() {
				if p := recover(); p != nil {
					t.Errorf("%q panicked: %v", s, p)
				}
			}()
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			if _, err := read(s); err == nil {
				t.Errorf("%q was accepted", s)
			}
			runtime.ReadMemStats(&after)
			if used := after.TotalAlloc - before.TotalAlloc; used > 1<<20 {
				t.Errorf("%q took %d bytes", s, used)
			}
		}()
	}
}
