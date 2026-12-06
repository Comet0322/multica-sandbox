// Command fake-llm stands in for an LLM provider in checks of the gateway.
// It answers every request with which key reached it, as the first 12 hex
// digits of the key's SHA-256 (never the key), and logs the same on stderr.
// A body with "stream": true is answered with two server-sent events, a
// second apart.
//
//	fake-llm -listen 127.0.0.1:8899
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)

func keyID(r *http.Request) (header, id string) {
	header, key := "x-api-key", r.Header.Get("X-Api-Key")
	if key == "" {
		header, key = "authorization", strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	}
	if key == "" {
		return "none", ""
	}
	sum := sha256.Sum256([]byte(key))
	return header, hex.EncodeToString(sum[:])[:12]
}

func main() {
	listen := flag.String("listen", "127.0.0.1:8899", "address to listen on")
	flag.Parse()
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var req struct {
			Model  string `json:"model"`
			Stream bool   `json:"stream"`
		}
		json.Unmarshal(body, &req)
		header, id := keyID(r)
		log.Printf("%s %s key in %s: sha256 %s", r.Method, r.URL.Path, header, id)
		if req.Stream {
			w.Header().Set("Content-Type", "text/event-stream")
			io.Copy(w, strings.NewReader(fmt.Sprintf("event: key\ndata: {\"header\":%q,\"key_sha256\":%q}\n\n", header, id)))
			w.(http.Flusher).Flush()
			time.Sleep(time.Second)
			io.Copy(w, strings.NewReader("event: message_stop\ndata: {}\n\n"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"path": r.URL.Path, "model": req.Model, "header": header, "key_sha256": id})
	})
	srv := &http.Server{Addr: *listen, ReadHeaderTimeout: 10 * time.Second}
	log.Fatal(srv.ListenAndServe())
}
