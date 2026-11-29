package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/aenawi/uhp-go/uhp"
)

// ask puts a question to the person and returns an answer that fits it, asking
// again, without the server, until one does. errWaiting means no answer came:
// stdin ended, or Ctrl-C.
//
// `shown` is the text the agent's turn ended with. §3.2 has a server put the
// question there too, so a client that shows only text still shows it; when it
// is already on screen, only the options are repeated.
func (g *gate) ask(ctx context.Context, q *uhp.OutputItem, shown string) (string, error) {
	fmt.Fprint(g.out, questionBlock(q, shown, time.Now()))
	for {
		fmt.Fprint(g.out, "> ")
		line, err := g.readAnswer(ctx, q.Kind == "secret")
		if err != nil {
			fmt.Fprintln(g.out)
			return "", err
		}
		if !g.terminal {
			// A terminal shows what was typed; a pipe does not, so the
			// transcript says it. Never a secret.
			if q.Kind == "secret" {
				fmt.Fprintln(g.out)
			} else {
				fmt.Fprintln(g.out, printable(line))
			}
		}
		ans, err := parseAnswer(q, line)
		if err != nil {
			fmt.Fprintf(g.out, "(%v)\n", err)
			continue
		}
		if q.Kind == "secret" {
			fmt.Fprintln(g.out, "(secret received; it is not shown)")
		}
		return ans, nil
	}
}

// questionBlock is a question as the person reads it: the prompt, unless the
// agent's text already ended on it, the options numbered, and how long it has
// left when the agent gave it a lifetime.
func questionBlock(q *uhp.OutputItem, shown string, now time.Time) string {
	var b strings.Builder
	b.WriteString("\n")
	prompt := printable(q.Prompt)
	if !strings.Contains(printable(shown), prompt) {
		fmt.Fprintf(&b, "? %s\n", prompt)
	}
	switch q.Kind {
	case "choice", "confirm":
		b.WriteString("Your answer — a number or an option's id:\n")
		for i, o := range q.Options {
			fmt.Fprintf(&b, "  %d) %s  [%s]\n", i+1, printable(o.Label), printable(o.ID))
		}
	case "secret":
		b.WriteString("Your answer is a secret: it is not shown as you type, not logged, and not " +
			"written into the conversation.\n")
	default:
		b.WriteString("Your answer, on one line:\n")
	}
	if q.ExpiresAt > 0 {
		left := time.Unix(q.ExpiresAt, 0).Sub(now).Round(time.Second)
		if left > 0 {
			fmt.Fprintf(&b, "(answer within %s, or the question expires)\n", left)
		} else {
			b.WriteString("(this question has expired; answer anyway and the agent is asked to ask again)\n")
		}
	}
	return b.String()
}

// parseAnswer turns what the person typed into the answer the question takes:
// an option's id for a choice or a confirm — by its number, its id, or its
// label, and y or n for a yes-or-no — and the text itself otherwise.
func parseAnswer(q *uhp.OutputItem, line string) (string, error) {
	typed := strings.TrimSpace(line)
	switch q.Kind {
	case "choice", "confirm":
		if n, err := strconv.Atoi(typed); err == nil && n >= 1 && n <= len(q.Options) {
			return q.Options[n-1].ID, nil
		}
		for _, o := range q.Options {
			if typed == o.ID {
				return o.ID, nil
			}
		}
		for _, o := range q.Options {
			if strings.EqualFold(typed, o.ID) || strings.EqualFold(typed, o.Label) {
				return o.ID, nil
			}
		}
		if id := shortYesNo(q, typed); id != "" {
			return id, nil
		}
		return "", fmt.Errorf("answer with a number from 1 to %d, or one of the ids in brackets", len(q.Options))
	default:
		if typed == "" {
			return "", errors.New("the answer is empty: type it, or press Ctrl-C to answer later")
		}
		if q.Kind == "secret" {
			// A secret is taken as typed: spaces may be part of it.
			return strings.TrimRight(line, "\r"), nil
		}
		return typed, nil
	}
}

// shortYesNo reads y and n as the yes and no of a question whose options are
// the two words.
func shortYesNo(q *uhp.OutputItem, typed string) string {
	var want string
	switch strings.ToLower(typed) {
	case "y":
		want = "yes"
	case "n":
		want = "no"
	default:
		return ""
	}
	for _, o := range q.Options {
		if strings.EqualFold(o.ID, want) {
			return o.ID
		}
	}
	return ""
}

// readAnswer waits for the person's next line, or for Ctrl-C. A secret is read
// with echo off when stdin is a terminal.
func (g *gate) readAnswer(ctx context.Context, secret bool) (string, error) {
	if secret && g.terminal {
		setEcho(false)
		defer setEcho(true)
	}
	select {
	case line, ok := <-g.lines:
		if !ok {
			return "", errWaiting
		}
		return line, nil
	case <-ctx.Done():
		return "", errWaiting
	}
}

// setEcho turns the terminal's echo off or on with stty, which every Unix
// terminal has; the standard library has no portable call for it, and this
// module takes no new dependencies. A terminal without stty shows the secret
// as it is typed, and the answer is still kept out of the conversation.
func setEcho(on bool) {
	arg := "-echo"
	if on {
		arg = "echo"
	}
	cmd := exec.Command("stty", arg)
	cmd.Stdin = os.Stdin
	_ = cmd.Run()
}
