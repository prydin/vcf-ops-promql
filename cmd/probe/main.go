// Command probe checks how a VCF Operations instance behaves.
package main

import (
	"bufio"
	"encoding/json"
	"flag"
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/prydin/ops-query/internal/ops"
	"golang.org/x/term"
)

func main() {
	if len(os.Args) < 2 {
		fatal(fmt.Errorf("usage: probe login|call|run|logout"))
	}
	var err error
	switch os.Args[1] {
	case "login":
		err = login(os.Args[2:])
	case "call":
		err = call(os.Args[2:])
	case "run":
		which := ""
		if len(os.Args) > 2 {
			which = os.Args[2]
		}
		err = run(which)
	case "logout":
		err = logout()
	default:
		err = fmt.Errorf("unknown command %q", os.Args[1])
	}
	if err != nil {
		fatal(err)
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "error:", err)
	os.Exit(1)
}

func envOrPrompt(env, label string) (string, error) {
	if v := os.Getenv(env); v != "" {
		return v, nil
	}
	fmt.Fprint(os.Stderr, label+": ")
	line, err := bufio.NewReader(os.Stdin).ReadString('\n')
	return strings.TrimSpace(line), err
}

func login(args []string) error {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	insecure := fs.Bool("insecure", false, "skip TLS certificate checks")
	source := fs.String("auth-source", "", "auth source name, empty for local accounts")
	host := fs.String("host", os.Getenv("OPS_HOST"), "Ops host")
	user := fs.String("user", os.Getenv("OPS_USER"), "Ops user name")
	fs.Parse(args)

	var err error
	if *host == "" {
		if *host, err = envOrPrompt("OPS_HOST", "Ops host"); err != nil {
			return err
		}
	}
	if *user == "" {
		if *user, err = envOrPrompt("OPS_USER", "User name"); err != nil {
			return err
		}
	}
	password := os.Getenv("OPS_PASSWORD")
	if password == "" {
		fmt.Fprintf(os.Stderr, "Password for %s: ", *user)
		b, err := term.ReadPassword(int(os.Stdin.Fd()))
		fmt.Fprintln(os.Stderr)
		if err != nil {
			return err
		}
		password = string(b)
	}

	reqBody := map[string]string{"username": *user, "password": password}
	if *source != "" {
		reqBody["authSource"] = *source
	}
	body, err := json.Marshal(reqBody)
	if err != nil {
		return err
	}
	res, err := newClient(*host, *insecure, nil).do(http.MethodPost, "/api/auth/token/acquire", body)
	if err != nil {
		return err
	}
	if res.Status != http.StatusOK {
		return fmt.Errorf("sign-in failed: HTTP %d %s", res.Status, res.Body)
	}
	var tok struct {
		Token     string `json:"token"`
		Validity  int64  `json:"validity"`
		ExpiresAt string `json:"expiresAt"`
	}
	if err := json.Unmarshal(res.Body, &tok); err != nil {
		return err
	}
	if tok.Token == "" {
		return fmt.Errorf("sign-in response held no token")
	}
	s := &ops.Session{Host: *host, Insecure: *insecure, Token: tok.Token, Validity: tok.Validity,
		ExpiresAt: tok.ExpiresAt, BasicAuth: map[string]int{}}

	// Basic auth can only be checked here, while the password is in memory.
	basic := newClient(*host, *insecure, func(r *http.Request) { r.SetBasicAuth(*user, password) })
	for _, p := range []string{"/api/versions/current", "/api/resources?pageSize=1"} {
		r, err := basic.do(http.MethodGet, p, nil)
		if err != nil {
			return err
		}
		s.BasicAuth[p] = r.Status
	}
	if err := s.Save(); err != nil {
		return err
	}
	fmt.Println("Signed in. Token expires", s.ExpiresAt)
	fmt.Println("Basic auth status codes:", s.BasicAuth)
	fmt.Println("Server certificate SHA-256:", res.Fingerprint)
	return nil
}

func call(args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("usage: probe call METHOD PATH [BODY-FILE]")
	}
	method, path := strings.ToUpper(args[0]), args[1]
	if err := checkReadOnly(method, path); err != nil {
		return err
	}
	var body []byte
	if len(args) > 2 {
		var err error
		if body, err = os.ReadFile(args[2]); err != nil {
			return err
		}
	}
	s, err := ops.LoadSession()
	if err != nil {
		return err
	}
	r, err := sessionClient(s).do(method, path, body)
	if err != nil {
		return err
	}
	fmt.Fprintf(os.Stderr, "HTTP %d, %d bytes, %s\n", r.Status, len(r.Body), r.Elapsed)
	_, err = os.Stdout.Write(r.Body)
	return err
}

func logout() error {
	s, err := ops.LoadSession()
	if err != nil {
		return err
	}
	r, err := sessionClient(s).do(http.MethodPost, "/api/auth/token/release", nil)
	if err != nil {
		return err
	}
	p, err := ops.SessionPath()
	if err != nil {
		return err
	}
	fmt.Println("Token release: HTTP", r.Status)
	return os.Remove(p)
}
