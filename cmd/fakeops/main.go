// Command fakeops serves a large made-up Ops inventory for benchmarks.
package main

import (
	"flag"
	"log"
	"net/http"
	"strings"

	"github.com/prydin/ops-query/internal/fakeops"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:9400", "address to serve on")
	vms := flag.Int("vms", 10000, "virtual machines")
	hosts := flag.Int("hosts", 500, "hosts")
	clusters := flag.Int("clusters", 50, "clusters")
	delays := flag.Bool("delays", true, "answer as slowly as the lab did")
	workers := flag.Int("workers", 8, "calls served at a time")
	login := flag.String("login", "", "the only account that can sign in, as `user:password`; without it every token works")
	flag.Parse()
	users := map[string]fakeops.User{}
	if name, password, ok := strings.Cut(*login, ":"); ok {
		users[name] = fakeops.User{Password: password}
	}
	s := fakeops.New(fakeops.Config{VMs: *vms, Hosts: *hosts, Clusters: *clusters, Delays: *delays, Workers: *workers, Users: users})
	log.Printf("%d VMs, %d hosts and %d clusters on http://%s", *vms, *hosts, *clusters, *listen)
	log.Fatal(http.ListenAndServe(*listen, s))
}
