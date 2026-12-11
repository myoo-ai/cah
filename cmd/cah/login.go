package main

import (
	"bufio"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"slices"
	"strings"
	"time"

	"github.com/myoo-ai/cah/internal/config"
	"github.com/myoo-ai/cah/internal/hub"
	"github.com/myoo-ai/cah/internal/login"
)

var loginUsage = "usage: cah login [-c hub.yml] [" + strings.Join(login.Providers, "|") + "]"

// logins opens the sign-ins of the hub in hub.yml.
func logins(path string) (*login.Logins, error) {
	cfg, err := config.Load(path)
	if err != nil {
		return nil, err
	}
	return login.New(hub.LoginDir(cfg), login.Options{Antigravity: login.AntigravityFromEnv()}), nil
}

// signIn signs the hub in to a subscription, or lists the sign-ins without one. It prints the address to open in a
// browser on any computer and reads back the code the vendor's last page shows, so it works over ssh.
func signIn(args []string) error {
	fs, path := flags("login")
	_ = fs.Parse(args)
	if fs.NArg() > 1 || (fs.NArg() == 1 && !slices.Contains(login.Providers, fs.Arg(0))) {
		return errors.New(loginUsage)
	}
	l, err := logins(*path)
	if err != nil {
		return err
	}
	if fs.NArg() == 0 {
		return listLogins(l)
	}
	provider := fs.Arg(0)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	s, err := l.Start(ctx, provider)
	if err != nil {
		return err
	}
	var a *login.Account
	if s.Code != "" {
		a, err = confirm(ctx, l, provider, s)
	} else {
		a, err = paste(ctx, l, provider, s, os.Stdin)
	}
	if err != nil {
		return err
	}
	fmt.Printf("\nSigned in to %s as %s.\n", provider, cmp.Or(a.Email, a.AccountID))
	models, err := l.Models(ctx, provider)
	if err != nil {
		fmt.Printf("The model list failed: %v\n", err)
		return nil
	}
	if len(models) == 0 {
		return nil
	}
	fmt.Print("\nModels:\n")
	for _, m := range models {
		fmt.Printf("  %s\n", m.ID)
	}
	fmt.Printf("\nUse one in hub.yml:\n\nmodels:\n  default:\n    provider: %s\n    model: %s\n", provider, models[0].ID)
	return nil
}

// confirm waits until the person entered the device code at the vendor.
func confirm(ctx context.Context, l *login.Logins, provider string, s *login.Start) (*login.Account, error) {
	fmt.Printf("Open %s in a browser, sign in and enter the code\n\n  %s\n\nWaiting for the confirmation...\n", s.URL, s.Code)
	interval := cmp.Or(s.Interval, 5*time.Second)
	for time.Now().Before(s.Expires) {
		select {
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		case <-time.After(interval):
		}
		a, err := l.Complete(ctx, provider, s.ID, "")
		if !errors.Is(err, login.ErrPending) {
			return a, err
		}
	}
	return nil, errors.New("the code expired before it was entered, run cah login again")
}

// paste reads the code of the vendor's last page until the vendor accepts it.
func paste(ctx context.Context, l *login.Logins, provider string, s *login.Start, in io.Reader) (*login.Account, error) {
	fmt.Printf("Open this address in a browser, sign in and allow access:\n\n%s\n\nThe last page shows a code. Paste it, or the whole address of that page, here:\n> ", s.URL)
	lines := bufio.NewScanner(in)
	for lines.Scan() {
		code := strings.TrimSpace(lines.Text())
		if code == "" {
			fmt.Print("> ")
			continue
		}
		a, err := l.Complete(ctx, provider, s.ID, code)
		if e, ok := errors.AsType[*login.Error](err); ok && e.Code == "validation" {
			fmt.Printf("%s\n> ", e.Message)
			continue
		}
		return a, err
	}
	return nil, cmp.Or(lines.Err(), errors.New("no code was pasted"))
}

func listLogins(l *login.Logins) error {
	for _, p := range login.Providers {
		a, err := l.Account(p)
		switch {
		case err != nil:
			return err
		case a == nil:
			fmt.Printf("%-12s not signed in\n", p)
		default:
			fmt.Printf("%-12s %s\n", p, cmp.Or(a.Email, a.AccountID))
		}
	}
	fmt.Printf("\n%s\n", loginUsage)
	return nil
}

// signOut forgets a sign-in.
func signOut(args []string) error {
	fs, path := flags("logout")
	_ = fs.Parse(args)
	if fs.NArg() != 1 || !slices.Contains(login.Providers, fs.Arg(0)) {
		return errors.New("usage: cah logout [-c hub.yml] " + strings.Join(login.Providers, "|"))
	}
	l, err := logins(*path)
	if err != nil {
		return err
	}
	if err := l.Logout(context.Background(), fs.Arg(0)); err != nil {
		return err
	}
	fmt.Printf("Signed out of %s.\n", fs.Arg(0))
	return nil
}
