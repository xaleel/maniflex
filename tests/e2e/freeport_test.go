package e2e

import (
	"fmt"
	"net"
	"os"
	"sync/atomic"
	"testing"
)

// freePort hands out ports below the range systems assign from by themselves,
// which starts at 32768 on Linux and 49152 on macOS and Windows. A port taken
// from that range with Listen(":0") and released can be given to any parallel
// test's httptest server or outgoing connection before its new owner binds it,
// which failed whichever test lost.
const (
	freePortFirst = 20000
	freePortCount = 12000
)

// nextPort starts at a different place in each process, since the lanes may run
// side by side.
var nextPort atomic.Uint32

func init() { nextPort.Store(uint32(os.Getpid()) * 101 % freePortCount) }

// freePort returns a TCP port that is free on every interface and that no other
// test in this process is given.
func freePort(t *testing.T) int {
	t.Helper()
	for range freePortCount {
		port := freePortFirst + int(nextPort.Add(1)%freePortCount)
		ln, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
		if err != nil {
			continue // in use
		}
		ln.Close()
		return port
	}
	t.Fatal("no free port")
	return 0
}
