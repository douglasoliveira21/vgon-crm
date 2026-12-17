package services

import (
	"bufio"
	"fmt"
	"net"
	"strings"
	"testing"
)

// fakeIMAP serves a mailbox with the messages 1..last.
func fakeIMAP(t *testing.T, last int) EmailChannelSettings {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				fmt.Fprint(conn, "* OK pronto\r\n")
				reader := bufio.NewReader(conn)
				for {
					line, err := reader.ReadString('\n')
					if err != nil {
						return
					}
					tag := strings.Fields(line)[0]
					var from, uid int
					if strings.Contains(line, "UID SEARCH") {
						from = 1
						if at := strings.Index(line, "SEARCH UID "); at >= 0 {
							fmt.Sscanf(line[at:], "SEARCH UID %d:*", &from)
						}
						fmt.Fprint(conn, "* SEARCH")
						for id := from; id <= last; id++ {
							fmt.Fprintf(conn, " %d", id)
						}
						fmt.Fprint(conn, "\r\n")
					} else if at := strings.Index(line, "UID FETCH "); at >= 0 {
						fmt.Sscanf(line[at:], "UID FETCH %d", &uid)
						body := fmt.Sprintf("From: C <c%d@x.test>\r\nSubject: S\r\n\r\noi", uid)
						fmt.Fprintf(conn, "* 1 FETCH (BODY[] {%d}\r\n%s)\r\n", len(body), body)
					}
					fmt.Fprintf(conn, "%s OK\r\n", tag)
				}
			}()
		}
	}()
	return EmailChannelSettings{IMAPHost: "127.0.0.1", IMAPPort: listener.Addr().(*net.TCPAddr).Port, Username: "u", Password: "p", Mailbox: "INBOX", MaxImport: 3}
}

// More new messages than one sync takes used to skip the oldest for good.
func TestIMAPBacklogIsNotSkipped(t *testing.T) {
	settings := fakeIMAP(t, 12)
	fetch := func() string {
		emails, last, err := fetchInboxEmails(settings)
		if err != nil {
			t.Fatal(err)
		}
		settings.LastUID = last
		ids := []string{}
		for _, item := range emails {
			ids = append(ids, fmt.Sprint(item.UID))
		}
		return strings.Join(ids, ",")
	}
	if got := fetch(); got != "10,11,12" {
		t.Fatalf("first import brought %s, want the most recent", got)
	}
	settings.LastUID = 5
	if got := fetch() + " " + fetch() + " " + fetch(); got != "6,7,8 9,10,11 12" {
		t.Fatalf("backlog: %s", got)
	}
}

func TestIMAPHugeMessageIsCut(t *testing.T) {
	size := maxIMAPLiteral + 1000
	input := fmt.Sprintf("* 1 FETCH (BODY[] {%d}\r\n%s)\r\na1 OK\r\n", size, strings.Repeat("x", size))
	_, literals, err := readIMAPResponseWithLiterals(bufio.NewReader(strings.NewReader(input)), "a1")
	if err != nil || len(literals) != 1 || len(literals[0]) != maxIMAPLiteral {
		t.Fatalf("%v, %d literals", err, len(literals))
	}
}

func TestPhoneSearchPatterns(t *testing.T) {
	for term, want := range map[string]string{
		"(31) 97777-6666": "%31977776666%,553177776666",
		"97777-6666":      "%977776666%",
		"031 9777":        "%319777%",
		"Ana 31":          "",
		"31":              "",
	} {
		if got := strings.Join(PhoneSearchPatterns(term), ","); got != want {
			t.Errorf("%q: %q, want %q", term, got, want)
		}
	}
}
