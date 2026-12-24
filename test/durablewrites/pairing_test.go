// Copyright ectobase contributors
// SPDX-License-Identifier: Apache-2.0

//go:build e2e

package durablewrites

import (
	"strings"
	"testing"
)

// TestTheTraceFindsWhatIsOutstanding: the pairing of the traces, on lines as
// Linux 7.3 writes them, finds a submission without a completion and a
// discard that has not returned, and follows a request through its merges.
func TestTheTraceFindsWhatIsOutstanding(t *testing.T) {
	const head = "     vol-boot_q0-2406    (   2391) [000] .....   "
	uring := []string{
		head + "147.000000: io_uring_submit_req: ring 00000000cd67cc78, req 0000000025bc1d54, user_data 0x1, opcode WRITEV, flags 0x0, sq_thread 0\n",
		head + "147.100000: io_uring_complete: ring 00000000cd67cc78, req 0000000025bc1d54, user_data 0x1, result 4096, cflags 0x0 extra1 0 extra2 0 \n",
		head + "147.200000: io_uring_submit_req: ring 00000000cd67cc78, req 0000000025bc1d54, user_data 0x2, opcode FSYNC, flags 0x0, sq_thread 0\n",
		head + "147.300000: sys_ioctl(fd: 0x1f, cmd: 0x1277, arg: 0x7f0000000000)\n",
		head + "147.400000: io_uring_submit_req: ring 00000000cd67cc78, req 00000000aaaaaaaa, user_data 0x3, opcode NOP, flags 0x0, sq_thread 0\n",
		head + "147.400001: io_uring_complete: ring 00000000cd67cc78, req 00000000aaaaaaaa, user_data 0x3, result 0, cflags 0x0 extra1 0 extra2 0 \n",
		"           other-7       (      7) [001] .....   147.450000: io_uring_submit_req: ring 0000000000000001, req 0000000000000002, user_data 0x9, opcode READV, flags 0x0, sq_thread 0\n",
		head + "147.500000: sys_ioctl(fd: 0x1f, cmd: 0x1277, arg: 0x7f0000000000)\n",
	}
	var got []string
	for _, s := range submissions(t, uring, 2391) {
		state := "done"
		if s.done == 0 {
			state = "outstanding"
		}
		got = append(got, s.op+" "+state)
	}
	if want := "WRITEV done, FSYNC outstanding, DISCARD done, NOP done, DISCARD outstanding"; strings.Join(got, ", ") != want {
		t.Errorf("submissions: %s, want %s", strings.Join(got, ", "), want)
	}
}
