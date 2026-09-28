// Lifecycle-test mock, local only. Two listeners:
//
//	:9000  fake Anthropic /v1/messages for the claude-api-key upstream
//	:9001  HTTP CONNECT proxy used as CPA's global proxy-url. It records every
//	       CONNECT (the plugin's quota polls to api.anthropic.com:443) and never
//	       forwards anything: the first HOLD_FIRST_SECONDS of the first CONNECT
//	       are held open to simulate an in-flight request, then the tunnel is
//	       refused.
package main

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"strconv"
	"sync/atomic"
	"time"
)

var connects atomic.Int64

func main() {
	log.SetFlags(0)
	logf := func(format string, args ...any) {
		log.Printf("%s "+format, append([]any{time.Now().UTC().Format("15:04:05")}, args...)...)
	}
	hold, _ := strconv.Atoi(os.Getenv("HOLD_FIRST_SECONDS"))

	messages := http.NewServeMux()
	var calls atomic.Int64
	messages.HandleFunc("/v1/messages", func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"msg_mock_%d","type":"message","role":"assistant","model":"claude-sonnet-5",`+
			`"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","stop_sequence":null,`+
			`"usage":{"input_tokens":2,"cache_creation_input_tokens":37019,"cache_read_input_tokens":0,"output_tokens":45}}`, n)
	})
	go func() { log.Fatal(http.ListenAndServe(":9000", messages)) }()

	proxy := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodConnect {
			logf("NON-CONNECT %s %s", r.Method, r.URL)
			http.Error(w, "refused", http.StatusForbidden)
			return
		}
		n := connects.Add(1)
		logf("CONNECT #%d %s", n, r.Host)
		if n == 1 && hold > 0 {
			hj, ok := w.(http.Hijacker)
			if !ok {
				return
			}
			conn, _, err := hj.Hijack()
			if err != nil {
				return
			}
			closed := make(chan struct{})
			go func() {
				buf := make([]byte, 1)
				_, _ = conn.Read(buf) // returns when the client gives up
				close(closed)
			}()
			select {
			case <-closed:
				logf("CONNECT #%d closed by client while held", n)
			case <-time.After(time.Duration(hold) * time.Second):
				logf("CONNECT #%d released by mock after %ds (still open on client side)", n, hold)
			}
			_, _ = conn.Write([]byte("HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\n\r\n"))
			_ = conn.Close()
			return
		}
		http.Error(w, "tunnel refused by mock", http.StatusBadGateway)
	})
	log.Fatal(http.ListenAndServe(":9001", proxy))
}
