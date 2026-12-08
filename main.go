package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		log.Fatal(err)
	}
}

func run(args []string) error {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Println("Usage: subsoil serve --config <configuration.json> [--listen <address>] [--registry-authz-listen <address>]\n       subsoil discover-apps --config <configuration.json>")
		return nil
	}
	if args[0] != "serve" && args[0] != "discover-apps" {
		return fmt.Errorf("unknown command %q", args[0])
	}
	flags := flag.NewFlagSet("serve", flag.ContinueOnError)
	configPath := flags.String("config", "", "Path to the service configuration")
	listen := flags.String("listen", "127.0.0.1:5000", "HTTP listen address")
	authzListen := flags.String("registry-authz-listen", "", "Private Envoy manifest authorization listen address")
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if *configPath == "" || flags.NArg() != 0 {
		return errors.New("provide a configuration file with --config")
	}
	file, err := os.Open(*configPath)
	if err != nil {
		return err
	}
	var config configuration
	err = decodeJSON(file, &config)
	file.Close()
	if err != nil {
		return fmt.Errorf("read configuration: %w", err)
	}
	if args[0] == "discover-apps" {
		return printBuiltInManifest(config)
	}
	svc, err := newService(config)
	if err != nil {
		return err
	}
	if svc.identity != nil {
		defer svc.identity.db.Close()
	}
	server := &http.Server{
		Addr:              *listen,
		Handler:           svc.routes(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if svc.identity != nil {
		go svc.refreshAppCatalog(ctx)
	}

	result := make(chan error, 2)
	var authz *http.Server
	if *authzListen != "" {
		listener, err := net.Listen("tcp", *authzListen)
		if err != nil {
			return fmt.Errorf("listen for manifest authorization: %w", err)
		}
		authz = &http.Server{
			Handler:           privateRoutes(svc),
			ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 10 * time.Second, WriteTimeout: 10 * time.Second,
		}
		defer authz.Close()
		go func() { result <- authz.Serve(listener) }()
	}
	go func() {
		log.Printf("Serving Subsoil on %s", server.Addr)
		result <- server.ListenAndServe()
	}()
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		deadline, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		appErr := server.Shutdown(deadline)
		if authz != nil {
			return errors.Join(appErr, authz.Shutdown(deadline))
		}
		return appErr
	}
}

func privateRoutes(svc *service) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /registry-origin", svc.authorizeRegistryOrigin)
	mux.HandleFunc("PUT /v2/", svc.authorizeRegistryManifest)
	return mux
}

func printBuiltInManifest(config configuration) error {
	if config.BuiltInApps == nil {
		return errors.New("configure the built-in apps before refreshing")
	}
	domain, ok := appDomain(config.BuiltInApps.Domain)
	if !ok || domain != config.BuiltInApps.Domain {
		return errors.New("configure an exact built-in app domain")
	}
	origin := (&url.URL{Scheme: "https", Host: domain}).String()
	_, raw, err := fetchAppManifest(context.Background(), appManifestClient(dialPublicApp), origin, domain, origin)
	if err != nil {
		return err
	}
	if _, _, err := config.BuiltInApps.applications(bytes.NewReader(raw), config.ClientID); err != nil {
		return err
	}
	_, err = os.Stdout.Write(raw)
	return err
}
