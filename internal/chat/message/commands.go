package message

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

func (u *User) handleCommand(line string) bool {
	parts := strings.Fields(line)
	cmd, args := parts[0], parts[1:]

	switch cmd {
	case "/disconnect":
		u.LeaveHub()
	case "/quit":
		_ = u.tty.WriteLine("Thanks for coming by!")
		u.Close()
		return true
	case "/join":
		if len(args) != 1 {
			_ = u.tty.WriteLine("Usage: /join <room>")
			return false
		}
		err := u.handleJoin(args[0])
		if err != nil {
			return false
		}
	case "/listrooms":
		if !u.canExecute() {
			return false
		}
		u.listHubs()
	case "/invite":
		if len(args) != 1 {
			_ = u.tty.WriteLine("Usage: /invite <username>")
			return false
		}
		if !u.canExecute() {
			return false
		}
		u.invite(args[0])
	case "/kick":
		if len(args) != 1 {
			_ = u.tty.WriteLine("Usage: /kick <username>")
			return false
		}
		if !u.canExecute() {
			return false
		}
		u.kick(args[0])
	default:
		_ = u.tty.WriteLine("Unknown command: " + cmd)
	}

	return false
}

func (u *User) canExecute() bool {
	if allowed, retryAfter := u.commandRateLimiter.Allow(time.Now()); !allowed {
		_ = u.tty.WriteLine("Too many room command attempts. Try again in " + formatRetryAfter(retryAfter) + ".")
		return false
	}
	return true
}

func (u *User) findTarget(username string) (string, bool) {
	target, err := u.hubMan.FindUser(username)
	if errors.Is(err, ErrUserNotFound) {
		_ = u.tty.WriteLine("User not found: " + username)
		return "", false
	}
	if err != nil {
		_ = u.tty.WriteLine("Cannot look up users right now. Please try again in a moment.")
		return "", false
	}
	return target, true
}

func (u *User) invite(username string) {
	hub := u.currentHubSafe()
	if hub == nil {
		_ = u.tty.WriteLine("You are not connected to any room. Use /join <room>.")
		return
	}

	target, ok := u.findTarget(username)
	if !ok {
		return
	}
	if target == u.fingerprint {
		_ = u.tty.WriteLine("You cannot invite yourself.")
		return
	}
	if err := hub.InviteUser(u, target); errors.Is(err, ErrNotAllowed) {
		_ = u.tty.WriteLine("Invite failed. Only the private room owner can invite users, or the room is full.")
		return
	} else if err != nil {
		_ = u.tty.WriteLine("Cannot invite right now. Please try again in a moment.")
		return
	}
	_ = u.tty.WriteLine("Invited " + username + ".")
}

func (u *User) kick(username string) {
	hub := u.currentHubSafe()
	if hub == nil {
		_ = u.tty.WriteLine("You are not connected to any room. Use /join <room>.")
		return
	}

	target, ok := u.findTarget(username)
	if !ok {
		return
	}

	if target == u.fingerprint {
		_ = u.tty.WriteLine("You cannot kick yourself.")
		return
	}

	switch err := hub.KickUser(u, target); {
	case errors.Is(err, ErrNotAllowed):
		_ = u.tty.WriteLine(
			"Kick failed. Only the private room owner can kick users in the current room.",
		)
		return
	case err != nil:
		_ = u.tty.WriteLine("Cannot kick right now. Please try again in a moment.")
		return
	}

	_ = u.tty.WriteLine("Kicked " + username + ".")
}

func (u *User) handleJoin(rawName string) error {
	if allowed, retryAfter := u.joinRateLimiter.Allow(time.Now()); !allowed {
		return u.tty.WriteLine("Too many room join attempts. Try again in " + formatRetryAfter(retryAfter) + ".")
	}

	hub, err := ValidateRoomName(rawName)
	if err != nil {
		return u.tty.WriteLine(SanitizeBody(err.Error()))
	}

	exists, err := u.hubMan.RoomExists(hub)
	if err != nil {
		return u.tty.WriteLine(joinErrorText(err))
	}
	if exists {
		return u.JoinHub(hub, nil)
	}

	answer, err := u.interogate("That room does not exist. Create it? [y/N]")
	if err != nil {
		return err
	}

	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		answer, err = u.interogate("Make it private? [y/N]")
		if err != nil {
			return err
		}
		switch strings.ToLower(strings.TrimSpace(answer)) {
		case "y", "yes":
			return u.JoinHub(hub, &HubOptions{
				Private:          true,
				OwnerFingerprint: u.Fingerprint(),
			})
		case "", "n", "no":
			return u.JoinHub(hub, &HubOptions{})
		default:
			return u.tty.WriteLine("Room not created. Please answer yes or no.")
		}
	case "", "n", "no":
		return nil
	default:
		return u.tty.WriteLine("Room not created. Please answer yes or no.")
	}
}

func (u *User) interogate(question string) (string, error) {
	if err := u.tty.WriteLine(question); err != nil {
		return "", err
	}

	answer, err := u.tty.ReadLine()
	if err != nil {
		return "", err
	}
	u.tty.EraseEcho(answer)
	return answer, nil
}

func (u *User) listHubs() {
	rooms, err := u.hubMan.ListRooms()
	if err != nil {
		_ = u.tty.WriteLine("Cannot list rooms right now. Please try again in a moment.")
		return
	}
	if len(rooms) == 0 {
		_ = u.tty.WriteLine("No active rooms.")
		return
	}
	var sb strings.Builder
	sb.WriteString("Active rooms:\r\n")
	for _, r := range rooms {
		fmt.Fprintf(&sb, "  %s (%d users)\r\n", r.Name, r.Count)
	}
	_ = u.tty.WriteLine(sb.String())
}
