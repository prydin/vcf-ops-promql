// Command fakeops serves a large made-up Ops inventory for benchmarks.
package main

import (
	"flag"
	"log"
	"net/http"

	"github.com/prydin/ops-query/internal/fakeops"
)

func main() {
	listen := flag.String("listen", "127.0.0.1:9400", "address to serve on")
	vms := flag.Int("vms", 10000, "virtual machines")
	hosts := flag.Int("hosts", 500, "hosts")
	clusters := flag.Int("clusters", 50, "clusters")
	delays := flag.Bool("delays", true, "answer as slowly as the lab did")
	workers := flag.Int("workers", 8, "calls served at a time")
	flag.Parse()
	s := fakeops.New(fakeops.Config{VMs: *vms, Hosts: *hosts, Clusters: *clusters, Delays: *delays, Workers: *workers})
	log.Printf("%d VMs, %d hosts and %d clusters on http://%s", *vms, *hosts, *clusters, *listen)
	log.Fatal(http.ListenAndServe(*listen, s))
}
