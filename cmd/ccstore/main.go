// Command ccstore syncs Claude Code state (~/.claude) through a Postgres-backed server.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/umer-a-khaliq/ccstore/internal/api"
	"github.com/umer-a-khaliq/ccstore/internal/client"
	"github.com/umer-a-khaliq/ccstore/internal/db"
	"github.com/umer-a-khaliq/ccstore/internal/server"
)

var version = "dev"

const usage = `ccstore: sync Claude Code state through a database.

Client:
  ccstore login --server URL --token TOKEN [--machine NAME]
  ccstore status                 show what a sync would do
  ccstore sync | push | pull     [--hook] [--background] [--timeout 60s]
  ccstore project list
  ccstore project link PROJECT_ID PATH   map a shared project id to a local folder
  ccstore project unlink PROJECT_ID
  ccstore hooks install | uninstall      install the Claude Code hooks below
  ccstore hook EVENT                     run as a hook (reads Claude's JSON on stdin):
                                         session-start | prompt | pre-edit | post-edit | stop | session-end
  ccstore lease list                     who is working on which conversation or file
  ccstore lease break KIND KEY           drop a lease left by a crashed session (KIND: session | file)

Server (database URL from --db or CCSTORE_DATABASE_URL):
  ccstore server [--listen :8080]
  ccstore admin user add NAME
  ccstore admin token create --user NAME --machine MACHINE
  ccstore admin token list
  ccstore admin token revoke ID

  ccstore version
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if len(os.Args) < 2 {
		fmt.Fprint(os.Stderr, usage)
		os.Exit(2)
	}
	var err error
	switch cmd, args := os.Args[1], os.Args[2:]; cmd {
	case "server":
		err = runServer(ctx, args)
	case "admin":
		err = runAdmin(ctx, args)
	case "login":
		err = runLogin(ctx, args)
	case "sync", "push", "pull", "status":
		err = runSync(ctx, cmd, args)
	case "project":
		err = runProject(ctx, args)
	case "hooks":
		err = runHooks(args)
	case "hook":
		os.Exit(runHook(ctx, args))
	case "lease":
		err = runLease(ctx, args)
	case "version":
		fmt.Println("ccstore", version)
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "ccstore:", err)
		os.Exit(1)
	}
}

func dbURL(fs *flag.FlagSet) *string {
	return fs.String("db", os.Getenv("CCSTORE_DATABASE_URL"), "Postgres URL")
}

func openDB(ctx context.Context, url string) (*db.DB, error) {
	if url == "" {
		return nil, errors.New("no database: pass --db or set CCSTORE_DATABASE_URL")
	}
	d, err := db.Open(ctx, url)
	if err != nil {
		return nil, err
	}
	if err := d.Migrate(ctx); err != nil {
		d.Close()
		return nil, fmt.Errorf("migrate: %w", err)
	}
	return d, nil
}

func runServer(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("server", flag.ExitOnError)
	url := dbURL(fs)
	listen := fs.String("listen", envOr("CCSTORE_LISTEN", ":8080"), "listen address")
	_ = fs.Parse(args)
	d, err := openDB(ctx, *url)
	if err != nil {
		return err
	}
	defer d.Close()
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	srv := &http.Server{Addr: *listen, Handler: (&server.Server{DB: d, Log: log}).Handler(),
		ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	log.Info("ccstore server listening", "addr", *listen, "version", version)
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func envOr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func runAdmin(ctx context.Context, args []string) error {
	if len(args) < 2 {
		return errors.New("usage: ccstore admin user add NAME | token create|list|revoke")
	}
	fs := flag.NewFlagSet("admin", flag.ExitOnError)
	url := dbURL(fs)
	user := fs.String("user", "", "user name")
	machine := fs.String("machine", "", "machine name")
	what := args[0] + " " + args[1]
	_ = fs.Parse(args[2:])
	d, err := openDB(ctx, *url)
	if err != nil {
		return err
	}
	defer d.Close()
	switch what {
	case "user add":
		if fs.NArg() != 1 {
			return errors.New("usage: ccstore admin user add NAME")
		}
		uid, sid, err := d.CreateUser(ctx, fs.Arg(0))
		if err != nil {
			return err
		}
		fmt.Printf("user %q created (id %d), personal store id %d\n", fs.Arg(0), uid, sid)
	case "token create":
		if *user == "" || *machine == "" {
			return errors.New("usage: ccstore admin token create --user NAME --machine MACHINE")
		}
		tok, err := d.CreateToken(ctx, *user, *machine)
		if err != nil {
			return err
		}
		fmt.Println(tok)
	case "token list":
		toks, err := d.ListTokens(ctx)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "ID\tUSER\tMACHINE\tREVOKED\tCREATED\tLAST USED")
		for _, t := range toks {
			last := "-"
			if t.LastUsed != nil {
				last = t.LastUsed.Format(time.DateTime)
			}
			fmt.Fprintf(tw, "%d\t%s\t%s\t%v\t%s\t%s\n", t.ID, t.User, t.Machine, t.Revoked, t.Created.Format(time.DateTime), last)
		}
		return tw.Flush()
	case "token revoke":
		id, err := strconv.ParseInt(fs.Arg(0), 10, 64)
		if err != nil {
			return errors.New("usage: ccstore admin token revoke ID")
		}
		return d.RevokeToken(ctx, id)
	default:
		return fmt.Errorf("unknown admin command %q", what)
	}
	return nil
}

func runLogin(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("login", flag.ExitOnError)
	srv := fs.String("server", "", "server URL, e.g. http://tc1:8080")
	tok := fs.String("token", "", "token from `ccstore admin token create`")
	machine := fs.String("machine", "", "this machine's name (default: the token's)")
	_ = fs.Parse(args)
	if *srv == "" || *tok == "" {
		return errors.New("usage: ccstore login --server URL --token TOKEN [--machine NAME]")
	}
	cfg, err := client.LoadConfig()
	if err != nil {
		cfg = &client.Config{}
	}
	cfg.Server, cfg.Token = *srv, *tok
	who, err := client.NewHTTP(cfg, 15*time.Second).WhoAmI(ctx)
	if err != nil {
		return err
	}
	cfg.Machine = who.Machine
	if *machine != "" {
		cfg.Machine = *machine
	}
	if err := cfg.Save(); err != nil {
		return err
	}
	fmt.Printf("logged in as %s on machine %q; config in %s\n", who.User, cfg.Machine, client.ConfigDir())
	for _, s := range who.Stores {
		fmt.Printf("  store %d %s (%s, %s)\n", s.ID, s.Name, s.Kind, s.Role)
	}
	return nil
}

func runSync(ctx context.Context, cmd string, args []string) error {
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	hook := fs.Bool("hook", false, "run as a Claude Code hook: log to file, never fail")
	background := fs.Bool("background", false, "detach and return at once")
	timeout := fs.Duration("timeout", 60*time.Second, "per-request timeout")
	release := fs.String("release-session", "", "after the run, release this session's leases")
	renew := fs.String("renew-session", "", "after the run, renew this session's conversation lease")
	_ = fs.Parse(args)
	timeoutSet := false
	fs.Visit(func(f *flag.Flag) { timeoutSet = timeoutSet || f.Name == "timeout" })
	if *hook && !timeoutSet {
		*timeout = 10 * time.Second // an unreachable server must not stall session start
	}

	out := io.Writer(os.Stdout)
	if *hook {
		f, err := openLog()
		if err != nil {
			return nil // a hook must not break Claude Code
		}
		defer f.Close()
		out = f
		fmt.Fprintf(f, "%s %s (pid %d)\n", time.Now().Format(time.RFC3339), cmd, os.Getpid())
		if *background {
			var rest []string
			for _, a := range args {
				if a != "--background" && a != "-background" {
					rest = append(rest, a)
				}
			}
			if err := client.Detach(append([]string{cmd}, rest...), f); err != nil {
				fmt.Fprintln(f, "detach:", err)
			}
			return nil
		}
	}
	err := doSync(ctx, cmd, *hook, *timeout, out)
	if *renew != "" {
		if cfg, cerr := client.LoadConfig(); cerr == nil {
			if rerr := client.RenewSessionLease(ctx, cfg, *renew); rerr != nil {
				var held *client.LeaseHeldError
				if errors.As(rerr, &held) {
					fmt.Fprintln(out, "renew lease: conversation now", held)
				} else {
					fmt.Fprintln(out, "renew lease:", rerr)
				}
			}
		}
	}
	if *release != "" {
		if rerr := releaseSession(ctx, *release); rerr != nil {
			fmt.Fprintln(out, "release leases:", rerr)
		} else {
			fmt.Fprintln(out, "released leases of session", *release)
		}
	}
	if err != nil && *hook {
		fmt.Fprintln(out, "error:", err)
		return nil
	}
	return err
}

func doSync(ctx context.Context, cmd string, hook bool, timeout time.Duration, out io.Writer) error {
	cfg, err := client.LoadConfig()
	if err != nil {
		return err
	}
	wait := 30 * time.Second
	if hook {
		wait = 0
	}
	unlock, err := client.Lock(wait)
	if err != nil {
		if hook && errors.Is(err, client.ErrLocked) {
			fmt.Fprintln(out, "skipped: another sync is running")
			return nil
		}
		return err
	}
	defer unlock()
	opts := client.Options{Timeout: timeout, Log: out}
	switch cmd {
	case "push":
		opts.Mode = client.ModePush
	case "pull":
		opts.Mode = client.ModePull
	case "status":
		opts.DryRun = true
	}
	rep, err := client.Run(ctx, cfg, opts)
	if rep != nil {
		fmt.Fprintln(out, rep)
	}
	return err
}

func openLog() (*os.File, error) {
	if err := os.MkdirAll(client.ConfigDir(), 0o700); err != nil {
		return nil, err
	}
	p := filepath.Join(client.ConfigDir(), "ccstore.log")
	if fi, err := os.Stat(p); err == nil && fi.Size() > 5<<20 {
		_ = os.Rename(p, p+".1")
	}
	return os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
}

func runProject(ctx context.Context, args []string) error {
	cfg, err := client.LoadConfig()
	if err != nil {
		return err
	}
	cl := client.NewHTTP(cfg, 30*time.Second)
	store, _, err := client.ResolveStore(ctx, cfg, cl)
	if err != nil {
		return err
	}
	sub := ""
	if len(args) > 0 {
		sub = args[0]
	}
	switch {
	case sub == "list" || sub == "":
		ps, err := cl.ListProjects(ctx, store)
		if err != nil {
			return err
		}
		home, _ := os.UserHomeDir()
		links := map[string]string{}
		for _, p := range ps {
			if p.Machine == cfg.Machine {
				links[p.ProjectID] = p.LocalDir
			}
		}
		pm := client.NewPathMap(home, links)
		tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "LOCAL FOLDER\tPROJECT ID\tLINKED")
		entries, _ := os.ReadDir(filepath.Join(cfg.Dir(), "projects"))
		for _, e := range entries {
			if e.IsDir() {
				_, linked := links[pm.ProjectID(e.Name())]
				fmt.Fprintf(tw, "%s\t%s\t%v\n", e.Name(), pm.ProjectID(e.Name()), linked)
			}
		}
		if err := tw.Flush(); err != nil {
			return err
		}
		if len(ps) > 0 {
			fmt.Println("\nlinks on the server:")
			for _, p := range ps {
				fmt.Printf("  %s -> %s (%s)\n", p.ProjectID, p.LocalDir, p.Machine)
			}
		}
		return nil
	case sub == "link" && len(args) == 3:
		local := args[2]
		if strings.ContainsAny(local, `/\`) {
			abs, err := filepath.Abs(local)
			if err != nil {
				return err
			}
			local = client.EncodeDir(abs)
		}
		if err := cl.PutProject(ctx, store, api.Project{ProjectID: args[1], Machine: cfg.Machine, LocalDir: local}); err != nil {
			return err
		}
		fmt.Printf("%s -> %s on %s\n", args[1], local, cfg.Machine)
		return nil
	case sub == "unlink" && len(args) == 2:
		return cl.PutProject(ctx, store, api.Project{ProjectID: args[1], Machine: cfg.Machine})
	}
	return errors.New("usage: ccstore project list | link PROJECT_ID PATH | unlink PROJECT_ID")
}

func runHooks(args []string) error {
	if len(args) != 1 || (args[0] != "install" && args[0] != "uninstall") {
		return errors.New("usage: ccstore hooks install | uninstall")
	}
	cfg, err := client.LoadConfig()
	if err != nil {
		cfg = &client.Config{}
	}
	p, err := client.InstallHooks(cfg.Dir(), args[0] == "uninstall")
	if err != nil {
		return err
	}
	fmt.Printf("hooks %sed in %s\n", args[0], p)
	return nil
}

func releaseSession(ctx context.Context, session string) error {
	cfg, err := client.LoadConfig()
	if err != nil {
		return err
	}
	cl := client.NewHTTP(cfg, 10*time.Second)
	store, _, err := client.ResolveStore(ctx, cfg, cl)
	if err != nil {
		return err
	}
	return cl.ReleaseLeases(ctx, store, client.LeaseHolder(cfg.Machine, session), "", "", false)
}

// runHook handles `ccstore hook EVENT` and returns the process exit code:
// 2 blocks the prompt or tool call (message on stderr), anything else allows.
func runHook(ctx context.Context, args []string) int {
	if len(args) != 1 {
		fmt.Fprintln(os.Stderr, "usage: ccstore hook", strings.Join(client.HookEvents, "|"))
		return 0
	}
	in := client.ParseHookInput(os.Stdin)
	logf, err := openLog()
	if err != nil {
		return 0
	}
	defer logf.Close()
	fmt.Fprintf(logf, "%s hook %s session=%s (pid %d)\n", time.Now().Format(time.RFC3339), args[0], in.SessionID, os.Getpid())
	cfg, err := client.LoadConfig()
	if err != nil {
		fmt.Fprintln(logf, "hook:", err)
		return 0
	}
	res := client.RunHook(ctx, cfg, args[0], in, logf)
	if len(res.Background) > 0 {
		if err := client.Detach(res.Background, logf); err != nil {
			fmt.Fprintln(logf, "detach:", err)
		}
	}
	if res.Block {
		fmt.Fprintln(os.Stderr, res.Message)
		return 2
	}
	return 0
}

func runLease(ctx context.Context, args []string) error {
	cfg, err := client.LoadConfig()
	if err != nil {
		return err
	}
	cl := client.NewHTTP(cfg, 15*time.Second)
	store, _, err := client.ResolveStore(ctx, cfg, cl)
	if err != nil {
		return err
	}
	switch {
	case len(args) == 0 || args[0] == "list":
		leases, err := cl.ListLeases(ctx, store)
		if err != nil {
			return err
		}
		tw := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "KIND\tKEY\tUSER\tMACHINE\tSESSION\tSINCE\tEXPIRES")
		for _, l := range leases {
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n", l.Kind, l.Key, l.User, l.Machine, l.Session,
				l.AcquiredAt.Local().Format(time.DateTime), l.ExpiresAt.Local().Format(time.DateTime))
		}
		return tw.Flush()
	case args[0] == "break" && len(args) == 3:
		return cl.ReleaseLeases(ctx, store, "", args[1], args[2], true)
	}
	return errors.New("usage: ccstore lease list | break KIND KEY")
}
