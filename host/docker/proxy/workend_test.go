package proxy

import (
	"io"
	"strings"
	"testing"
	"time"
)

func TestARequestThatMovesDataEndsWorkAtItsResponsesEnd(t *testing.T) {
	const h = "Host: docker\r\n"
	for _, c := range []struct {
		name, req string
		ends      bool
	}{
		{"load", "POST /v1.47/images/load?quiet=1 HTTP/1.1\r\n" + h + "Content-Length: 3\r\n\r\nabc", true},
		{"save", "GET /v1.47/images/get?names=x HTTP/1.1\r\n" + h + "\r\n", true},
		{"pull", "POST /v1.47/images/create?fromImage=alpine&tag=3 HTTP/1.1\r\n" + h + "Content-Length: 0\r\n\r\n", true},
		{"push", "POST /v1.47/images/x/push?tag=1 HTTP/1.1\r\n" + h + "Content-Length: 0\r\n\r\n", true},
		{"copy in", "PUT /v1.47/containers/c/archive?path=/ HTTP/1.1\r\n" + h + "Content-Length: 3\r\n\r\nabc", true},
		{"copy out", "GET /v1.47/containers/c/archive?path=/ HTTP/1.1\r\n" + h + "\r\n", true},
		{"export", "GET /v1.47/containers/c/export HTTP/1.1\r\n" + h + "\r\n", true},
		{"commit", "POST /v1.47/commit?container=c HTTP/1.1\r\n" + h + "Content-Length: 0\r\n\r\n", true},
		{"build", "POST /v1.47/build?t=x HTTP/1.1\r\n" + h + "Content-Length: 3\r\n\r\nabc", true},
		{"copy's look", "HEAD /v1.47/containers/c/archive?path=/ HTTP/1.1\r\n" + h + "\r\n", false},
		{"ps", "GET /v1.47/containers/json HTTP/1.1\r\n" + h + "\r\n", false},
		{"inspect", "GET /v1.47/containers/c/json HTTP/1.1\r\n" + h + "\r\n", false},
		{"a container's start", "POST /v1.47/containers/c/start HTTP/1.1\r\n" + h + "Content-Length: 0\r\n\r\n", false},
		{"BuildKit's session", "POST /session HTTP/1.1\r\n" + h + "Upgrade: h2c\r\nConnection: Upgrade\r\nX-Docker-Expose-Session-Uuid: u\r\n\r\n", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newWorkEngine(t)
			close(e.release)
			p := workProxy(t, e)
			ended := make(chan struct{}, 4)
			p.OnWorkEnded(time.Hour, func() { ended <- struct{}{} })
			conn := send(t, p, e, c.req)
			defer conn.Close()
			select {
			case <-ended:
				if !c.ends {
					t.Fatal("work said to have ended")
				}
			case <-time.After(300 * time.Millisecond):
				if c.ends {
					t.Fatal("work not said to have ended with the response")
				}
			}
			if c.ends {
				io.WriteString(conn, "GET /v1.47/containers/json HTTP/1.1\r\n"+h+"\r\n")
				select {
				case what := <-e.arrived:
					if !strings.HasSuffix(what, "/containers/json") {
						t.Fatalf("the engine had %q", what)
					}
				case <-time.After(5 * time.Second):
					t.Fatal("the second request never reached the engine")
				}
				select {
				case <-ended:
					t.Fatal("a question after it said work ended")
				case <-time.After(200 * time.Millisecond):
				}
			}
		})
	}
}
