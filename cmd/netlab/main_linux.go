// Run the exact player options against a private Linux test adapter. Read credentials on stdin.
package main

import (
	"civlink/core/wan"
	"fmt"
	"io"
	"os"
	"strconv"
	"syscall"
	"time"
)

func main() {
	if len(os.Args) != 4 {
		panic("netlab CORE SERVER_IP SEAT")
	}
	seat, e := strconv.Atoi(os.Args[3])
	if e != nil {
		panic("seat")
	}
	data, e := io.ReadAll(io.LimitReader(os.Stdin, 2048))
	if e != nil {
		panic("read")
	}
	r, e := wan.FromHub(os.Args[2], data, time.Now())
	if e != nil {
		panic(e)
	}
	args, e := r.Args(seat)
	if e != nil {
		panic(e)
	}
	fmt.Fprintln(os.Stderr, "validated invitation")
	e = syscall.Exec(os.Args[1], append([]string{os.Args[1]}, args...), []string{"PATH=/usr/sbin:/usr/bin:/sbin:/bin", "HOME=/tmp", r.CredentialEnv()})
	panic(e)
}
