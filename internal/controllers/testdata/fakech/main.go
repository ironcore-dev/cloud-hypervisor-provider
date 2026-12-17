// SPDX-FileCopyrightText: Contributors to the IronCore project
// SPDX-License-Identifier: Apache-2.0

// fakech serves the subset of the cloud-hypervisor API used by the provider on --api-socket.
package main

import (
	"flag"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
)

func main() {
	socket := flag.String("api-socket", "", "")
	flag.Bool("v", false, "")
	flag.Parse()

	l, err := net.Listen("unix", *socket)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	var mu sync.Mutex
	state := ""
	set := func(s string) { mu.Lock(); state = s; mu.Unlock() }

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/vmm.ping", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"version":"fake"}`)
	})
	mux.HandleFunc("GET /api/v1/vm.info", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		s := state
		mu.Unlock()
		if s == "" {
			http.Error(w, "VM is not created", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"config":{"payload":{}},"state":%q}`, s)
	})
	mux.HandleFunc("PUT /api/v1/vm.create", func(w http.ResponseWriter, _ *http.Request) {
		set("Created")
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("PUT /api/v1/vm.boot", func(w http.ResponseWriter, _ *http.Request) {
		set("Running")
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("PUT /api/v1/vm.shutdown", func(w http.ResponseWriter, _ *http.Request) {
		set("Shutdown")
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("PUT /api/v1/vm.delete", func(w http.ResponseWriter, _ *http.Request) {
		set("")
		w.WriteHeader(http.StatusNoContent)
	})

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM)
	go func() {
		<-sig
		_ = l.Close()
		os.Exit(0)
	}()

	_ = http.Serve(l, mux)
}
