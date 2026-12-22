package host

import (
	"fmt"

	"golang.org/x/sys/unix"
)

func process(pid int) (string, int, string) {
	info, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil || info.Proc.P_pid != int32(pid) {
		return "", 0, ""
	}
	p := &info.Proc
	return unix.ByteSliceToString(p.P_comm[:]), int(info.Eproc.Ppid), fmt.Sprint(p.P_starttime.Nano())
}
