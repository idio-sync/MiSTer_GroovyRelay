// Command groovypi-receiver turns a Raspberry Pi 4 with a VGA666 adapter into a
// target for Groovy senders: it shows the video fields and plays the sound that
// arrive over the network. See appliance/groovypi.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovypi/app"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovypi/audio"
	"github.com/idio-sync/MiSTer_GroovyRelay/internal/groovypi/render"
)

// version can be set at build time with -ldflags "-X main.version=...".
var version = "dev"

const defaultConfigPath = "/boot/firmware/groovypi.toml"

type options struct {
	config   string
	port     int            // 0 = from the settings
	pattern  *render.Preset // nil = receive
	logLevel slog.Level
	version  bool
}

func parseArgs(args []string, output io.Writer) (options, error) {
	var o options
	var pattern string
	fs := flag.NewFlagSet("groovypi-receiver", flag.ContinueOnError)
	fs.SetOutput(output)
	fs.StringVar(&o.config, "config", defaultConfigPath, "settings `file`")
	fs.IntVar(&o.port, "port", 0, "UDP port to receive on, instead of the one in the settings")
	fs.StringVar(&pattern, "pattern", "", "show the field test in this `mode` (480i or 240p) instead of receiving")
	fs.TextVar(&o.logLevel, "log-level", slog.LevelInfo, "least important messages to log: debug, info, warn or error")
	fs.BoolVar(&o.version, "version", false, "print the version and exit")
	if err := fs.Parse(args); err != nil {
		return o, err // already reported
	}
	fail := func(err error) (options, error) {
		fmt.Fprintln(output, err)
		return o, err
	}
	if fs.NArg() > 0 {
		return fail(fmt.Errorf("unexpected argument %q", fs.Arg(0)))
	}
	if o.port < 0 || o.port > 65535 {
		return fail(fmt.Errorf("-port %d is not a port number", o.port))
	}
	switch pattern {
	case "":
	case render.Preset480i.Name:
		o.pattern = &render.Preset480i
	case render.Preset240p.Name:
		o.pattern = &render.Preset240p
	default:
		return fail(fmt.Errorf("-pattern %q is not 480i or 240p", pattern))
	}
	return o, nil
}

func main() { os.Exit(run(os.Args[1:], os.Stdout, os.Stderr)) }

func run(args []string, stdout, stderr io.Writer) int {
	o, err := parseArgs(args, stderr)
	switch {
	case errors.Is(err, flag.ErrHelp):
		return 0
	case err != nil:
		return 2
	case o.version:
		fmt.Fprintln(stdout, "groovypi-receiver", version)
		return 0
	}
	if runtime.GOOS != "linux" {
		fmt.Fprintln(stderr, "groovypi-receiver only runs on a Raspberry Pi 4 with a VGA666 adapter, under Linux. See appliance/groovypi/README.md.")
		return 1
	}

	log := newAsyncWriter(stderr)
	defer log.close(time.Second)
	slog.SetDefault(slog.New(slog.NewTextHandler(log, &slog.HandlerOptions{Level: o.logLevel})))
	return serve(o)
}

func serve(o options) int {
	// The first signal stops us cleanly. A second one, if that takes too long,
	// has its usual effect.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	context.AfterFunc(ctx, stop)

	slog.Info("groovypi-receiver starting", "version", version)
	cfg, problems := app.LoadConfig(o.config)
	for _, p := range problems {
		slog.Warn("settings: " + p)
	}
	if o.port != 0 {
		cfg.Port = o.port
	}
	slog.Info("settings", "file", o.config, "port", cfg.Port, "swap_fields", cfg.SwapFields,
		"audio_device", cfg.AudioDevice, "audio_delay_ms", cfg.AudioDelay.Milliseconds())

	r, err := render.OpenKMS(render.KMSOptions{})
	if err != nil {
		slog.Error("cannot open the display", "err", err)
		return 1
	}
	if o.pattern != nil {
		err = app.RunFieldTest(ctx, r, *o.pattern, cfg.SwapFields)
	} else {
		err = app.New(cfg, r, audio.OpenALSA, app.Options{}).Run(ctx)
	}
	if err != nil {
		slog.Error("stopping: the display cannot be used", "err", err)
		return 1
	}
	slog.Info("stopped")
	return 0
}
