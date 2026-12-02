package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"os"
	"sync/atomic"
	"time"
)

// Set at build time for this disposable application, never the Agent.
var fixturePort string

func main() {
	marker, err := os.ReadFile("/marker")
	if err != nil {
		panic(err)
	}
	if len(os.Args) == 2 && os.Args[1] == "--marker" {
		fmt.Print(string(marker))
		return
	}
	token := make([]byte, 16)
	if _, err := rand.Read(token); err != nil {
		panic(err)
	}
	instance := hex.EncodeToString(token)
	fmt.Printf("Auth Modes instance %s %s", instance, marker)
	stdinMode := len(os.Args) == 2 && os.Args[1] == "--stdin-echo"
	var input atomic.Value
	input.Store("")
	server := &http.Server{Addr: "127.0.0.1:" + fixturePort}
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%sinstance:%s\n", marker, instance)
		if stdinMode {
			fmt.Fprintf(w, "input:%s\n", input.Load().(string))
		}
	})
	if !stdinMode {
		panic(server.ListenAndServe())
	}
	go func() {
		if err := server.ListenAndServe(); err != http.ErrServerClosed {
			panic(err)
		}
	}()
	scanner := bufio.NewScanner(os.Stdin)
	if !scanner.Scan() {
		panic("expected ordinary stdin value")
	}
	input.Store(scanner.Text())
	fmt.Printf("Auth Modes accepted input %s\n", scanner.Text())
	if !scanner.Scan() || scanner.Text() != "quit" {
		panic("expected ordinary quit")
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := server.Shutdown(ctx); err != nil {
		panic(err)
	}
	fmt.Println("Auth Modes stdin complete")
}
