//go:build windows

package desktop

import (
	"os"
	"strconv"
	"strings"
)

func fakeBrowserPipe() (in, out *os.File, ok bool) {
	for _, a := range os.Args {
		v, found := strings.CutPrefix(a, "--remote-debugging-io-pipes=")
		if !found {
			continue
		}
		l, r, _ := strings.Cut(v, ",")
		rh, err1 := strconv.ParseUint(l, 10, 32)
		wh, err2 := strconv.ParseUint(r, 10, 32)
		if err1 != nil || err2 != nil {
			return nil, nil, false
		}
		return os.NewFile(uintptr(rh), "in"), os.NewFile(uintptr(wh), "out"), true
	}
	return nil, nil, false
}
