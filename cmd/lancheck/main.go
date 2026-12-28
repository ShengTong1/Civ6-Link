// lancheck is a development fixture for two authorized devices on one private network.
package main

import (
	"bufio"
	"civlink/core/lan"
	"context"
	"flag"
	"fmt"
	"os"
	"time"
)

func run() error {
	host := flag.String("host", "", "Host interface IPv4 address")
	group := flag.Bool("broadcast", false, "Include 3 directed broadcasts on the verified LAN")
	flag.Parse()
	if *host != "" {
		all, e := lan.Networks()
		if e != nil {
			return e
		}
		for _, n := range all {
			if n.Prefix.Addr().String() != *host {
				continue
			}
			h, e := lan.Start(n)
			if e != nil {
				return e
			}
			defer h.Close()
			fmt.Println(h.Code)
			stop := make(chan struct{})
			go func() { bufio.NewReader(os.Stdin).ReadString('\n'); close(stop) }()
			select {
			case <-stop:
			case <-h.Done():
			}
			fmt.Printf("host direct=%d group=%d\n", h.Direct.Load(), h.Group.Load())
			return nil
		}
		return fmt.Errorf("invalid host network")
	}
	scanner := bufio.NewScanner(os.Stdin)
	if !scanner.Scan() {
		return fmt.Errorf("provide one temporary test code on stdin")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 18*time.Second)
	defer cancel()
	r, e := lan.Check(ctx, scanner.Text(), *group)
	if e != nil {
		return e
	}
	fmt.Println(r.Summary())
	if r.Samples != 20 || r.Large != 5 || (*group && r.Group != 3) {
		return fmt.Errorf("incomplete checks")
	}
	return nil
}
func main() {
	if e := run(); e != nil {
		fmt.Fprintln(os.Stderr, e)
		os.Exit(1)
	}
}
