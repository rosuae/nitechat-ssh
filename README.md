# NiteChat SSH

NiteChat is a lightweight multi-room terminal chat server written in Go.
Users connect over SSH, choose a room, and exchange short messages without
needing a separate client application.

## Features

- SSH public-key authentication with a persistent Ed25519 host key
- Multiple chat rooms with room membership and user counts
- Several server instances can share the same rooms and users through Redis
- Room creation on demand, with empty rooms removed automatically
- Broadcast messages to everyone in the current room
- Basic SSH terminal and PTY support
- `/disconnect` and `/quit` commands for leaving a room or session
- `/invite` and `/kick` for private-room moderation
- Configurable message length, room size and connection limits
- Per-user message rate limiting with escalating cooldowns
- Per-user room-join limiting with temporary bans
- Username/room-name validation and message sanitization against terminal injection

## Requirements

- Docker with Compose 2.24 or newer
- An SSH client
- Go 1.27.1 or newer, only to run the server outside Docker

## Quick start

Run these from the repository root.

1. Create the server's SSH host key, without a passphrase. The server does not
   start without it:

   ```bash
   mkdir -p cmd/nite-chat/.ssh
   ssh-keygen -t ed25519 -f cmd/nite-chat/.ssh/host_ed25519
   ```

2. Copy `.env.example` to `.env`, then uncomment `REDIS_PASSWORD` and set it to a
   long random value of letters and digits.

3. Start the server and Redis:

   ```bash
   docker compose up --build -d
   ```

The server listens on TCP port `2222` by default. Connect with:

```bash
ssh -p 2222 yourname@localhost
```

Pick a name explicitly: by default `ssh` sends your local account name, which
is rejected if it contains spaces or other disallowed characters (see
[Names and input sanitization](#names-and-input-sanitization)).

Keep the host key private and back it up: if it changes, users get a "host
identification has changed" warning. Use the same key on every server. Type `/listrooms` to see active rooms, then
join or create one:

```text
/listrooms
/join lounge
```

Once connected to a room, type a message and press Enter. Messages longer
than 500 characters are rejected by default. Messages are limited to five messages in
five seconds per user. Exceeding that limit starts a five-second cooldown;
repeated violations double the cooldown up to 30 seconds. Ten room-join
attempts within one minute result in a 30-second temporary ban from joining
rooms.

## Configuration

Copy `.env.example` to `.env` and change what you need, then restart the server.
Real environment variables win over the file. `.env` is not committed, so it can
hold the Redis password.

| Variable | Default | Description |
| --- | --- | --- |
| `PORT` | `2222` | TCP port to listen on. |
| `REDIS_ADDR` | `localhost:6379` | Redis address. |
| `REDIS_PASSWORD` | none | Redis password. Required by `compose.yaml`. |
| `HOST_KEY_PATH` | `cmd/nite-chat/.ssh/host_ed25519` | SSH host key file. Compose always uses the default file. |
| `MAX_USERS_PER_ROOM` | `21` | Room size. Use the same value on every server. |
| `MAX_MESSAGE_LENGTH` | `500` | Longest message, in characters. |
| `MAX_CONNECTIONS` | `500` | Open connections per server. |
| `MAX_CONNECTIONS_PER_IP` | `5` | Open connections per IP address. |

## Client commands

Available after connecting:

| Command | Description |
| --- | --- |
| `/listrooms` | List active rooms and their user counts. |
| `/join <room>` | Join an existing room or confirm creation of a new room. |
| `/disconnect` | Leave the current room without closing the SSH session. |
| `/invite <username>` | Invite a connected user to the current private room (owner only). |
| `/kick <username>` | Remove a user from the current private room and end their session (owner only). |
| `/quit` | Close the chat session. |

The displayed username combines the SSH username with the last eight
characters of the public-key fingerprint.

## Private rooms

When creating a room, answer `y` when asked whether it should be private.
Private rooms can only be joined by the owner and users invited with:

```text
/invite <username>
```

The private-room owner can remove a connected member with:

```text
/kick <username>
```

Ownership is tied to the owner's SSH public-key fingerprint, not their
displayed username. This allows the owner to reconnect and retain ownership.

If the owner disconnects, the private room remains available to its other
connected users. Any user who disconnects is removed from the room. The room
is deleted about 30 seconds after it becomes empty.

## Names and input sanitization

Everything one user sends ends up on other users' terminals, so input is
checked before it is shown to anyone. Otherwise a crafted name or message
could inject ANSI escape sequences (clear screens, recolour text, fake system
messages) or use invisible Unicode to spoof what others see.

- **Usernames** (the SSH login name) are lowercased and must match
  `^[a-z0-9][a-z0-9_.-]{0,23}$`. `system`, `server`, `admin` and `root` are
  reserved. Names are ASCII-only, so look-alike letters (e.g. Cyrillic `а`)
  can't be used to impersonate someone. An invalid name gets a message
  explaining the rules, then the session is closed.
- **Room names** follow the same rules (up to 32 characters) and are
  lowercased, so `General` and `general` are the same room.
- **Message bodies** keep normal Unicode text and emoji. Control characters
  (ESC, the single-byte CSI `U+009B`, DEL, …) and invisible formatting
  characters (bidi overrides like `U+202E`, zero-width spaces) are stripped.
  Messages are sanitized before the empty and length checks.
- **System messages** are shown with a `*** ` prefix, which no username can
  produce, so users can't fake server announcements.

The rules live in `internal/chat/message/validate.go`, with tests in
`validate_test.go`.

## Stopping the server

With Docker:

```bash
docker compose down
```

This keeps the bans. Adding `-v` deletes them.

When running with `go run`, enter `/quit` in the server's terminal. `/quit`
entered in an SSH session only closes that client session.

## Banning users

In the server console, for all servers that share the Redis. With Docker, open
the console with `docker attach --sig-proxy=false nite-chat-local` and leave it
with `Ctrl+C`:

```text
/ban <username>
/unban <fingerprint>
```

`/ban` needs the full displayed name of a connected user. It prints the key
fingerprint to use with `/unban`. A ban covers one SSH key, so it does not stop
someone from returning with a new key.

## Architecture

The executable entry point is in `cmd/nite-chat`. The SSH server and chat
session lifecycle are implemented in `internal/chat`, while `internal/hostkey`
loads the host key.

Each SSH connection creates a `message.User`. The user reads input from its
terminal and sends messages to the selected `Hub`. A `HubManager` creates,
lists, and removes rooms. A hub publishes messages to Redis, and every server
with that room open delivers them to its own users, including the sender. Each user has a
buffered receive channel and a listener goroutine that writes incoming
messages to the SSH terminal.

```text
SSH client
    |
    v
message.User ---> Hub ---> Redis ---> Hub on each server ---> connected users
      |                                                            |
      +--- input                                 terminal output ---+
```

## Project layout

```text
cmd/nite-chat/             Application entry point and server console
internal/chat/             SSH server, hubs, and session management
internal/chat/message/     Users, commands, terminals, and chat messages
internal/hostkey/          SSH host-key loading
```

Rooms, logins, bans and the last 30 messages of each room are kept in Redis. People
who join see those messages, and they are deleted with the room. Rooms and
logins expire after about 30 seconds unless a server renews them, so a crashed
server's users disappear on their own. Bans never expire.

When any user, including the owner of a private room, disconnects, they are
removed from their current room.

## Development

Format the code:

```bash
gofmt -w ./cmd ./internal
```

Build the application:

```bash
go build ./...
```

Run the tests with the race detector, without needing a local C compiler:

```bash
docker run --rm -v "${PWD}:/src" -w /src golang:1.27.1 go test -race ./...
```

To try several servers on one machine, start Docker Compose, then run a second
server on another port. It uses the same Redis:

```bash
PORT=2223 go run ./cmd/nite-chat
```

In PowerShell: `$env:PORT=2223; go run ./cmd/nite-chat`

An SSH key can only be logged in once, so use a different key for each test user.
