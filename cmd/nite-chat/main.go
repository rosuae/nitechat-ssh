package main

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"nite-chat/internal/chat"
	"nite-chat/internal/hostkey"

	"github.com/redis/go-redis/v9"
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

	port := envOr("PORT", "2222")
	redisAddr := envOr("REDIS_ADDR", "localhost:6379")
	fmt.Println("Redis address:", redisAddr)

	rdb := redis.NewClient(&redis.Options{
		Addr:     redisAddr,
		Password: os.Getenv("REDIS_PASSWORD"),
		// without this, go-redis ignores context deadlines on socket reads and writes
		ContextTimeoutEnabled: true,
	})
	defer rdb.Close()

	if err := rdb.Ping(ctx).Err(); err != nil {
		fmt.Println("cannot reach Redis at", redisAddr+":", err)
		os.Exit(1)
	}

	server := chat.NewServer(net.JoinHostPort("", port), signer, rdb)

	serverErr := make(chan error, 1)
	go func() {
		serverErr <- server.ListenAndServe()
	}()

	quit := make(chan struct{}, 1)
	go readConsole(server, quit)

	fmt.Println("Commands: /ban <username>, /unban <fingerprint>, /quit to stop the server.")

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

func readConsole(server *chat.Server, quit chan<- struct{}) {
	scanner := bufio.NewScanner(os.Stdin)
	for scanner.Scan() {
		command, arg, _ := strings.Cut(strings.TrimSpace(scanner.Text()), " ")
		arg = strings.TrimSpace(arg)

		switch command {
		case "/quit":
			quit <- struct{}{}
			return
		case "/ban":
			if fingerprint, err := server.Ban(arg); err != nil {
				fmt.Println("ban failed:", err)
			} else {
				fmt.Println("banned", arg+", undo with: /unban", fingerprint)
			}
		case "/unban":
			if unbanned, err := server.Unban(arg); err != nil {
				fmt.Println("unban failed:", err)
			} else if !unbanned {
				fmt.Println("not banned:", arg)
			} else {
				fmt.Println("unbanned", arg)
			}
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

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
