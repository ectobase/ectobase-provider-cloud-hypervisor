// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

package pausedreceive

import (
	"maps"
	"regexp"
	"strconv"
	"testing"
)

// heartbeat matches a complete line of a vCPU's counter: HB-<cpu>-<count>. Without the line's end the
// count can be the first digits of a longer one that the guest is still printing.
var heartbeat = regexp.MustCompile(`HB-(\d)-(\d+)\r?\n`)

// beats are the highest count of each vCPU's counter in out.
func beats(out string) map[string]int {
	last := map[string]int{}
	for _, m := range heartbeat.FindAllStringSubmatch(out, -1) {
		n, _ := strconv.Atoi(m[2])
		last[m[1]] = max(last[m[1]], n)
	}
	return last
}

func TestBeats(t *testing.T) {
	for name, c := range map[string]struct {
		out  string
		want map[string]int
	}{
		"nothing":                       {"", map[string]int{}},
		"the highest of each":           {"HB-0-10000\r\nHB-1-20000\r\nHB-0-30000\r\n", map[string]int{"0": 30000, "1": 20000}},
		"an unfinished line":            {"HB-1-20000\r\nHB-0-630", map[string]int{"1": 20000}},
		"an unfinished line, later on":  {"HB-0-620000\r\nHB-0-630", map[string]int{"0": 620000}},
		"the rest of a line cut before": {"0000\r\nHB-2-640000\r\n", map[string]int{"2": 640000}},
		"a line without a return":       {"HB-3-10000\n", map[string]int{"3": 10000}},
	} {
		if got := beats(c.out); !maps.Equal(got, c.want) {
			t.Errorf("%s: beats(%q) = %v, want %v", name, c.out, got, c.want)
		}
	}
}
