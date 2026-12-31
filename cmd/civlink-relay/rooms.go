package main

import (
	"civlink/core/relay"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"text/tabwriter"
	"time"
)

// runRooms implements the read-only "rooms" subcommand. It only issues GET
// requests to a relay's loopback management endpoint and never renders any
// credential: the server never sends one, and the client only prints the
// fields it understands.
func runRooms(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("civlink-relay rooms", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addr := fs.String("addr", relay.AdminDefaultListen, "loopback address of the relay management interface")
	asJSON := fs.Bool("json", false, "print the raw JSON response")
	watch := fs.Bool("watch", false, "refresh every second until interrupted")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintln(stderr, "rooms: unexpected positional arguments")
		return 2
	}
	if err := validRoomsAddr(*addr); err != nil {
		fmt.Fprintln(stderr, "rooms:", err)
		return 2
	}
	client := &roomsClient{base: "http://" + *addr, http: &http.Client{Timeout: 2 * time.Second}}
	for {
		body, status, err := client.rooms()
		if err != nil {
			fmt.Fprintf(stderr, "rooms: cannot reach the management interface at %s\n", *addr)
			fmt.Fprintln(stderr, "rooms: it is off by default; start the relay with --admin-listen 127.0.0.1:34801 (loopback only)")
			return 2
		}
		if status != http.StatusOK {
			fmt.Fprintf(stderr, "rooms: management interface returned HTTP %d: %s\n", status, apiError(body))
			return 1
		}
		if *asJSON {
			_, _ = stdout.Write(body)
			if len(body) == 0 || body[len(body)-1] != '\n' {
				fmt.Fprintln(stdout)
			}
		} else {
			printRoomsTable(stdout, body)
		}
		if !*watch {
			return 0
		}
		time.Sleep(time.Second)
	}
}

type roomsClient struct {
	base string
	http *http.Client
}

func (c *roomsClient) rooms() ([]byte, int, error) {
	resp, err := c.http.Get(c.base + "/v1/rooms")
	if err != nil {
		return nil, 0, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, resp.StatusCode, err
	}
	return body, resp.StatusCode, nil
}

func apiError(body []byte) string {
	var payload struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(body, &payload); err == nil && payload.Error != "" {
		return payload.Error
	}
	s := strings.TrimSpace(string(body))
	if len(s) > 160 {
		s = s[:160]
	}
	if s == "" {
		return "(empty response)"
	}
	return s
}

// printRoomsTable renders the /v1/rooms response as an aligned table. Room ids
// are masked by the server by default; no credential is ever present.
func printRoomsTable(w io.Writer, body []byte) {
	var listing struct {
		Rooms []struct {
			RoomID          string `json:"room_id"`
			Members         int    `json:"members"`
			Online          int    `json:"online"`
			Capacity        int    `json:"capacity"`
			State           string `json:"state"`
			ExpiresAt       string `json:"expires_at"`
			InviteExpiresAt string `json:"invite_expires_at"`
		} `json:"rooms"`
		Truncated bool `json:"truncated"`
	}
	if err := json.Unmarshal(body, &listing); err != nil {
		fmt.Fprintln(w, "rooms: unexpected response from management interface")
		return
	}
	if len(listing.Rooms) == 0 {
		fmt.Fprintln(w, "no rooms")
		return
	}
	sort.Slice(listing.Rooms, func(i, j int) bool { return listing.Rooms[i].RoomID < listing.Rooms[j].RoomID })
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	fmt.Fprintln(tw, "ROOM\tSTATE\tMEMBERS\tONLINE\tCAPACITY\tINVITE_EXPIRES\tROOM_EXPIRES")
	for _, r := range listing.Rooms {
		fmt.Fprintf(tw, "%s\t%s\t%d\t%d\t%d\t%s\t%s\n",
			r.RoomID, r.State, r.Members, r.Online, r.Capacity, r.InviteExpiresAt, r.ExpiresAt)
	}
	_ = tw.Flush()
	if listing.Truncated {
		fmt.Fprintln(w, "(truncated)")
	}
}

// validRoomsAddr keeps the client on loopback: the management interface is
// never meant to be reached over the network, so --addr must be a loopback
// IP:port (or localhost:port).
func validRoomsAddr(addr string) error {
	if addr == "" {
		return errors.New("--addr requires a loopback IP:port")
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return errors.New("--addr requires an IP:port such as " + relay.AdminDefaultListen)
	}
	if strings.EqualFold(host, "localhost") {
		return nil
	}
	ip := net.ParseIP(host)
	if ip == nil || !ip.IsLoopback() {
		return errors.New("--addr only accepts a loopback address (127.0.0.1 or [::1])")
	}
	return nil
}
