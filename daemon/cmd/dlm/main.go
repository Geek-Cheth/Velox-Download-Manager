package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"time"

	"dlm/internal/engine"
	"dlm/internal/nativehost"
	"dlm/internal/server"
)

func openBrowser(url string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	case "darwin":
		cmd = exec.Command("open", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	if err := cmd.Start(); err == nil {
		go cmd.Wait()
	}
}

func defaultDirs() (configDir, downloadDir string) {
	baseCfg, err := os.UserConfigDir()
	if err != nil || baseCfg == "" {
		home, _ := os.UserHomeDir()
		baseCfg = filepath.Join(home, ".config")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(baseCfg, "velox-dm"), filepath.Join(home, "Downloads")
}

func printJSON(v any) {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

type daemonOptions struct {
	host             string
	port             int
	downloadDir      string
	defaultDownload  string
	configDir        string
	openUI           bool
	explicitEndpoint bool
}

func handleLockedDaemon(opts daemonOptions, requestedURL, token string, openBrowserFn func(string)) error {
	deadline := time.Now().Add(1500 * time.Millisecond)
	for {
		if ok, _ := nativehost.CheckDaemonHealth(requestedURL, token, 300*time.Millisecond); ok {
			if opts.openUI && openBrowserFn != nil {
				openBrowserFn(requestedURL + "/#token=" + token)
			}
			log.Printf("Velox Download Manager already running on %s", requestedURL)
			return nil
		}
		if activeURL := nativehost.ReadDaemonURL(opts.configDir); activeURL != "" && activeURL != requestedURL {
			if ok, _ := nativehost.CheckDaemonHealth(activeURL, token, 300*time.Millisecond); ok {
				if opts.openUI && !opts.explicitEndpoint && openBrowserFn != nil {
					openBrowserFn(activeURL + "/#token=" + token)
					log.Printf("Velox Download Manager already running on %s", activeURL)
					return nil
				}
				return fmt.Errorf("Velox Download Manager is already running for %s on %s (requested %s)", opts.configDir, activeURL, requestedURL)
			}
		}
		if !time.Now().Before(deadline) {
			break
		}
		time.Sleep(150 * time.Millisecond)
	}
	if activeURL := nativehost.ReadDaemonURL(opts.configDir); activeURL != "" && activeURL != requestedURL {
		return fmt.Errorf("Velox Download Manager is already running for %s on %s (requested %s)", opts.configDir, activeURL, requestedURL)
	}
	return fmt.Errorf("another Velox Download Manager instance is already using config directory %s", opts.configDir)
}

func runDaemon(ctx context.Context, opts daemonOptions, openBrowserFn func(string)) error {
	bindHost, bindPort, url, err := nativehost.ValidateLoopbackTarget(opts.host, opts.port)
	if err != nil {
		return err
	}
	addr := net.JoinHostPort(bindHost, strconv.Itoa(bindPort))
	token, err := nativehost.LoadOrCreateAPIToken(opts.configDir)
	if err != nil {
		return fmt.Errorf("failed to initialize API authentication: %w", err)
	}
	dashboardURL := url + "/#token=" + token

	lock, err := nativehost.TryAcquireFileLock(nativehost.DaemonLockPath(opts.configDir))
	if err != nil {
		if errors.Is(err, nativehost.ErrFileLocked) {
			return handleLockedDaemon(opts, url, token, openBrowserFn)
		}
		return fmt.Errorf("failed to acquire daemon lock: %w", err)
	}
	defer lock.Unlock()

	nativehost.RemoveDaemonURL(opts.configDir)
	defer nativehost.RemoveDaemonURL(opts.configDir)

	ln, listenErr := net.Listen("tcp", addr)
	if listenErr != nil {
		return fmt.Errorf("failed to listen on %s: %w", addr, listenErr)
	}

	dlDir := opts.defaultDownload
	if opts.downloadDir != "" {
		dlDir = opts.downloadDir
	}

	mgr, err := engine.NewManager(opts.configDir, dlDir)
	if err != nil {
		_ = ln.Close()
		return fmt.Errorf("failed to initialize download manager: %w", err)
	}

	if opts.downloadDir != "" {
		s := mgr.GetSettings()
		s.DownloadDir = opts.downloadDir
		_, _ = mgr.UpdateSettings(s)
	}

	srv, err := server.NewServer(mgr, token)
	if err != nil {
		mgr.Shutdown()
		_ = ln.Close()
		return fmt.Errorf("failed to initialize HTTP server: %w", err)
	}

	if err := nativehost.WriteDaemonURL(opts.configDir, url); err != nil {
		srv.Close()
		mgr.Shutdown()
		_ = ln.Close()
		return fmt.Errorf("failed to record daemon endpoint: %w", err)
	}

	httpServer := &http.Server{
		Handler:           srv.Handler(),
		ReadHeaderTimeout: 15 * time.Second,
	}

	log.Printf("Velox Download Manager listening on %s", url)
	log.Printf("Download folder: %s", mgr.GetSettings().DownloadDir)
	log.Printf("State directory: %s", opts.configDir)

	if opts.openUI && openBrowserFn != nil {
		go func() {
			timer := time.NewTimer(250 * time.Millisecond)
			defer timer.Stop()
			select {
			case <-timer.C:
				openBrowserFn(dashboardURL)
			case <-ctx.Done():
			}
		}()
	}

	errCh := make(chan error, 1)
	go func() {
		if err := httpServer.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	var serveErr error
	select {
	case <-ctx.Done():
		log.Printf("Shutting down gracefully...")
	case err := <-errCh:
		if err != nil {
			serveErr = fmt.Errorf("server error: %w", err)
		}
	}

	nativehost.RemoveDaemonURL(opts.configDir)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = httpServer.Shutdown(shutdownCtx)
	srv.Close()
	mgr.Shutdown()
	log.Println("Shutdown complete.")
	return serveErr
}

func main() {
	defCfg, defDl := defaultDirs()

	// Chrome native messaging must be detected BEFORE flag.Parse() so Chrome's
	// positional origin / --parent-window args don't break flag parsing.
	if nativehost.IsNativeHostInvocation(os.Args) {
		err := nativehost.Serve(os.Stdin, os.Stdout, nativehost.NativeConfig(os.Args, defCfg))
		if err == nil || errors.Is(err, io.EOF) {
			os.Exit(0)
		}
		// Keep stdout reserved for native messaging frames.
		os.Exit(1)
	}

	host := flag.String("host", "127.0.0.1", "Loopback address to bind")
	port := flag.Int("port", 6888, "Port to listen on")
	dir := flag.String("dir", "", "Default download directory override")
	configDir := flag.String("config", defCfg, "Directory for persistent state and settings")
	openUI := flag.Bool("open", false, "Open Web UI in default browser on startup")
	nativeHostFlag := flag.Bool("native-host", false, "Run as Chrome native messaging host")
	installFlag := flag.Bool("install", false, "Install native messaging host manifests")
	uninstallFlag := flag.Bool("uninstall", false, "Uninstall native messaging host manifests")
	statusFlag := flag.Bool("status", false, "Show native messaging host install status")
	extensionID := flag.String("extension-id", "", "Extra Chrome extension ID(s), comma-separated")
	binaryPath := flag.String("binary", "", "Binary path to embed in native host manifest")
	flag.Parse()

	explicitEndpoint := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "host" || f.Name == "port" {
			explicitEndpoint = true
		}
	})

	if *nativeHostFlag {
		err := nativehost.Serve(os.Stdin, os.Stdout, nativehost.Config{
			ConfigDir:  *configDir,
			BinaryPath: *binaryPath,
		})
		if err == nil || errors.Is(err, io.EOF) {
			os.Exit(0)
		}
		os.Exit(1)
	}

	installOpts := nativehost.InstallOptions{
		BinaryPath:        *binaryPath,
		ConfigDir:         *configDir,
		ExtraExtensionIDs: []string{*extensionID},
	}

	if *installFlag {
		res := nativehost.Install(installOpts)
		printJSON(res)
		if !res.OK {
			os.Exit(1)
		}
		return
	}
	if *uninstallFlag {
		res := nativehost.Uninstall(installOpts)
		printJSON(res)
		if !res.OK {
			os.Exit(1)
		}
		return
	}
	if *statusFlag {
		res := nativehost.Status(installOpts)
		printJSON(res)
		if !res.OK {
			os.Exit(1)
		}
		return
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	opts := daemonOptions{
		host:             *host,
		port:             *port,
		downloadDir:      *dir,
		defaultDownload:  defDl,
		configDir:        *configDir,
		openUI:           *openUI,
		explicitEndpoint: explicitEndpoint,
	}
	if err := runDaemon(ctx, opts, openBrowser); err != nil {
		stop()
		log.Fatal(err)
	}
}
