package host

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

func process(pid int) (string, int, string) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return "", 0, ""
	}
	s := string(b)
	left, right := strings.IndexByte(s, '('), strings.LastIndexByte(s, ')')
	if left < 0 || right <= left {
		return "", 0, ""
	}
	fields := strings.Fields(s[right+1:]) // starts at field 3 (state), starttime is field 22
	if len(fields) < 20 {
		return "", 0, ""
	}
	parent, _ := strconv.Atoi(fields[1])
	return s[left+1 : right], parent, fields[19]
}
