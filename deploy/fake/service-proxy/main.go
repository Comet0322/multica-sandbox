// Command service-proxy stands in for the manager's Kubernetes Service in
// the end-to-end scenario failover (deploy/k8s/e2e), where the manager's
// replicas run on this host. Like a Service without publishNotReadyAddresses,
// it sends each new TCP connection to a replica that is Ready (its /readyz
// answers 200, probed every second), in turn, and refuses it while none is;
// a connection already made stays with its replica until either end closes
// it. The follower is Ready too and forwards to the leader, so each replica
// gets its share.
//
//	service-proxy LISTEN=PORT-NAME... -- REPLICA=POD-ADDR,ADMIN-ADDR...
//
// For example, the pods' and the administrators' listeners of two replicas:
//
//	service-proxy 0.0.0.0:8796=pods 127.0.0.1:8797=admin -- \
//	    a=127.0.0.1:8801,127.0.0.1:8803 b=127.0.0.1:8802,127.0.0.1:8804
//
// It logs every change of the Ready replicas and, when stopped (SIGTERM),
// how many connections it sent to each: "connections a=N b=M".
package main

import (
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"
)

type replica struct {
	name string
	// addr is the replica's address for each port name: pods, admin.
	addr map[string]string
}

type proxy struct {
	replicas []replica
	mu       sync.Mutex
	ready    []string
	// next is the turn among the Ready replicas, and sent how many
	// connections each was sent, by name.
	next int
	sent map[string]int
}

func main() {
	listens, replicas, err := parseArgs(os.Args[1:])
	if err != nil {
		log.Fatalf("service-proxy: %v", err)
	}
	p := &proxy{replicas: replicas, sent: map[string]int{}}
	for addr, port := range listens {
		ln, err := net.Listen("tcp", addr)
		if err != nil {
			log.Fatalf("service-proxy: %v", err)
		}
		go p.serve(ln, port)
	}
	log.Printf("service-proxy: listening on %v", listens)
	go p.probe(time.Second)
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, os.Interrupt)
	<-stop
	p.mu.Lock()
	defer p.mu.Unlock()
	var counts []string
	for _, r := range p.replicas {
		counts = append(counts, fmt.Sprintf("%s=%d", r.name, p.sent[r.name]))
	}
	log.Printf("service-proxy: connections %s", strings.Join(counts, " "))
}

// parseArgs reads LISTEN=PORT-NAME pairs, then "--", then
// NAME=POD-ADDR,ADMIN-ADDR replicas.
func parseArgs(args []string) (map[string]string, []replica, error) {
	i := slices.Index(args, "--")
	if i < 1 || i == len(args)-1 {
		return nil, nil, fmt.Errorf("usage: service-proxy LISTEN=pods|admin... -- NAME=POD-ADDR,ADMIN-ADDR...")
	}
	listens := map[string]string{}
	for _, a := range args[:i] {
		addr, port, ok := strings.Cut(a, "=")
		if !ok || (port != "pods" && port != "admin") {
			return nil, nil, fmt.Errorf("bad listener %q, want ADDR=pods or ADDR=admin", a)
		}
		listens[addr] = port
	}
	var replicas []replica
	for _, a := range args[i+1:] {
		name, addrs, ok := strings.Cut(a, "=")
		pods, admin, ok2 := strings.Cut(addrs, ",")
		if !ok || !ok2 {
			return nil, nil, fmt.Errorf("bad replica %q, want NAME=POD-ADDR,ADMIN-ADDR", a)
		}
		replicas = append(replicas, replica{name: name, addr: map[string]string{"pods": pods, "admin": admin}})
	}
	return listens, replicas, nil
}

// probe asks every replica's /readyz each period, forever, and keeps the
// list of those that answered 200.
func (p *proxy) probe(period time.Duration) {
	client := &http.Client{Timeout: period}
	for {
		var ready []string
		for _, r := range p.replicas {
			resp, err := client.Get("http://" + r.addr["pods"] + "/readyz")
			if err != nil {
				continue
			}
			_, _ = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				ready = append(ready, r.name)
			}
		}
		p.mu.Lock()
		if !slices.Equal(ready, p.ready) {
			log.Printf("service-proxy: ready replicas %v (were %v)", ready, p.ready)
		}
		p.ready = ready
		p.mu.Unlock()
		time.Sleep(period)
	}
}

// target is the address of the next Ready replica's port, in turn, empty
// while none is.
func (p *proxy) target(port string) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	if len(p.ready) == 0 {
		return ""
	}
	name := p.ready[p.next%len(p.ready)]
	p.next++
	for _, r := range p.replicas {
		if r.name == name {
			p.sent[name]++
			return r.addr[port]
		}
	}
	return ""
}

func (p *proxy) serve(ln net.Listener, port string) {
	for {
		c, err := ln.Accept()
		if err != nil {
			log.Fatalf("service-proxy: %v", err)
		}
		go p.forward(c.(*net.TCPConn), port)
	}
}

// forward joins the connection to a Ready replica's port, or closes it
// when none is Ready, as a Service with no ready endpoint refuses it.
func (p *proxy) forward(c *net.TCPConn, port string) {
	defer c.Close()
	addr := p.target(port)
	if addr == "" {
		return
	}
	up, err := net.DialTimeout("tcp", addr, 2*time.Second)
	if err != nil {
		return
	}
	defer up.Close()
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(up, c)
		_ = up.(*net.TCPConn).CloseWrite()
		close(done)
	}()
	_, _ = io.Copy(c, up)
	_ = c.CloseWrite()
	<-done
}
