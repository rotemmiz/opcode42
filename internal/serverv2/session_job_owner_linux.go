package serverv2

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"sync"
)

var shellJobBootID = sync.OnceValue(func() string {
	id, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return strings.TrimSpace(string(id))
})

func shellJobProcessStart(pid int) (string, error) {
	raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return "", err
	}
	// The command field can contain spaces and closing parentheses.
	tail := string(raw)
	fields := strings.Fields(tail[strings.LastIndexByte(tail, ')')+1:])
	if len(fields) < 20 {
		return "", errors.New("invalid process stat")
	}
	if fields[0] == "Z" {
		return "", os.ErrProcessDone
	}
	// After the command field, stat starts at field 3. Start time is field 22.
	return shellJobBootID() + ":" + fields[19], nil
}
