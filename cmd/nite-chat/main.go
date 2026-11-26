package main

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"nite-chat/internal/chat"
	"nite-chat/internal/hostkey"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	hostKeyPath, err := hostkey.DefaultPath()
	if err != nil {
		fmt.Println("failed to find host key directory:", err)
		os.Exit(1)
	}

	signer, err := hostkey.LoadSigner(hostKeyPath)
	if err != nil {
		fmt.Println("failed to load host key:", err)
		os.Exit(1)
	}

	server := chat.NewServer(":2222", signer, false)

	serverErr := make(chan error, 1)
	go func() {
		serverErr <- server.ListenAndServe()
	}()

	quit := make(chan struct{}, 1)
	go readConsole(quit)

	fmt.Println("/quit to stop the server.")

	select {
	case <-ctx.Done():
		fmt.Println("received stop signal")
	case <-quit:
	case err := <-serverErr:
		if err != nil {
			fmt.Println("server stopped with error:", err)
			os.Exit(1)
		}
		return
	}

	if err := server.Shutdown(); err != nil {
		fmt.Println("failed to shutdown server:", err)
		os.Exit(1)
	}
	if err := <-serverErr; err != nil {
		fmt.Println("server stopped with error:", err)
		os.Exit(1)
	}
	fmt.Println("server stopped successfully")
}

func readConsole(quit chan<- struct{}) {
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		command := strings.TrimSpace(scanner.Text())

		switch command {
		case "/quit":
			quit <- struct{}{}
			return
		case "":
			continue
		default:
			fmt.Println("unknown command:", command)
		}
	}
	if err := scanner.Err(); err != nil {
		fmt.Println("failed to read terminal command:", err)
	}
}
