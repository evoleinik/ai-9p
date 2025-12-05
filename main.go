package main

import (
	"flag"
	"fmt"
	"log"
	"os"

	go9p "github.com/knusbaum/go9p"
)

func main() {
	addr := flag.String("addr", "localhost:5640", "address to listen on")
	verbose := flag.Bool("v", false, "verbose output")
	flag.Parse()

	if *verbose {
		go9p.Verbose = true
	}

	claude := NewClaude()
	fsys := BuildFS(claude)

	fmt.Fprintf(os.Stderr, "ai-9p serving on %s\n", *addr)
	fmt.Fprintf(os.Stderr, "Mount with: 9pfuse 'tcp!%s' /mnt/ai\n", *addr)

	if err := go9p.Serve(*addr, fsys.Server()); err != nil {
		log.Fatal(err)
	}
}
