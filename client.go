package configsdk

import (
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Client is the main client for interacting with Config Service.
type Client struct {
	host          string
	serviceToken  string
	encryptionKey []byte

	httpClient     *http.Client
	requestTimeout time.Duration
	retryCount     int
	retryDelay     time.Duration

	watchIdleTimeout time.Duration // <= 0 disables the watch idle timeout
	environment      string
	restartDebounce  time.Duration // RestartOnChange debounce window
	restartJitter    time.Duration // upper bound (exclusive) of the random addition to the window
	// restartConnectCooldown: a connect trigger within this of a successful fetch is postponed until it ends; <= 0 disables.
	restartConnectCooldown time.Duration
	logger                 *slog.Logger

	onError  func(error)
	onChange func(configName string)

	closeCh   chan struct{}
	closeOnce sync.Once
}

// New creates a new Config Service client with the given options.
// It validates all required parameters and returns an error if any are missing or invalid.
func New(opts Options) (*Client, error) {
	if err := validateOptions(opts); err != nil {
		return nil, err
	}

	key, err := hex.DecodeString(opts.EncryptionKey)
	if err != nil {
		return nil, errors.New("configsdk: encryption key is not valid hex")
	}

	opts.applyDefaults()

	// Copy the HTTP client so the caller's instance is never mutated, and never
	// follow redirects (the service token must not be forwarded to other hosts).
	hc := *opts.HTTPClient
	hc.CheckRedirect = noRedirect

	return &Client{
		host:             strings.TrimRight(opts.Host, "/"),
		serviceToken:     opts.ServiceToken,
		encryptionKey:    key,
		httpClient:       &hc,
		requestTimeout:   opts.RequestTimeout,
		retryCount:       opts.RetryCount,
		retryDelay:       opts.RetryDelay,
		watchIdleTimeout: opts.WatchIdleTimeout,
		environment:      opts.Environment,
		restartDebounce:  defaultRestartDebounce,
		restartJitter:    defaultRestartJitter,

		restartConnectCooldown: defaultRestartConnectCooldown,
		logger:                 opts.Logger,
		onError:                opts.OnError,
		onChange:               opts.OnChange,
		closeCh:                make(chan struct{}),
	}, nil
}

func validateOptions(opts Options) error {
	if opts.Host == "" {
		return errors.New("configsdk: Host is required")
	}
	u, err := url.Parse(opts.Host)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		// The Host value is deliberately not echoed: it may contain credentials.
		return errors.New("configsdk: Host must be an absolute http(s) URL")
	}
	if u.Scheme == "http" && !opts.AllowInsecureHTTP && !isLoopbackHost(u.Hostname()) {
		return ErrInsecureHost
	}
	if opts.ServiceToken == "" {
		return errors.New("configsdk: ServiceToken is required")
	}
	if opts.EncryptionKey == "" {
		return errors.New("configsdk: EncryptionKey is required")
	}
	if len(opts.EncryptionKey) != 64 {
		return errors.New("configsdk: EncryptionKey must be 64 hex characters (32 bytes)")
	}
	return nil
}

func (c *Client) log() *slog.Logger {
	if c.logger != nil {
		return c.logger
	}
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

// noRedirect makes the HTTP client return 3xx responses instead of following them.
func noRedirect(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }

// isLoopbackHost reports whether host is "localhost" or a loopback IP literal.
func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// Close closes the client and terminates all active SSE watch connections.
func (c *Client) Close() error {
	c.closeOnce.Do(func() {
		close(c.closeCh)
	})
	return nil
}

// NewFromEnv creates a new Client from the environment variables read by
// OptionsFromEnv; it is OptionsFromEnv followed by New.
func NewFromEnv() (*Client, error) {
	opts, err := OptionsFromEnv()
	if err != nil {
		return nil, err
	}
	return New(opts)
}

// OptionsFromEnv returns Options filled from environment variables:
//   - CONFIG_SERVICE_HOST
//   - CONFIG_SERVICE_TOKEN or CONFIG_SERVICE_TOKEN_FILE (path to a file with the token)
//   - CONFIG_SERVICE_KEY or CONFIG_SERVICE_KEY_FILE (path to a file with the key)
//   - CONFIG_SERVICE_ALLOW_INSECURE_HTTP (optional, boolean; permits plain-http non-loopback hosts; an invalid value means false)
//   - CONFIG_SERVICE_ENVIRONMENT (optional; config environment, empty = service default)
//
// The token and the key are read with EnvOrFile. Nothing is validated here:
// set any other fields (Logger, timeouts, callbacks) and pass the result to
// New, which validates it. On error the returned Options is the zero value.
func OptionsFromEnv() (Options, error) {
	token, err := EnvOrFile("CONFIG_SERVICE_TOKEN")
	if err != nil {
		return Options{}, err
	}
	key, err := EnvOrFile("CONFIG_SERVICE_KEY")
	if err != nil {
		return Options{}, err
	}
	allowHTTP, _ := strconv.ParseBool(os.Getenv("CONFIG_SERVICE_ALLOW_INSECURE_HTTP"))
	return Options{
		AllowInsecureHTTP: allowHTTP,
		Host:              os.Getenv("CONFIG_SERVICE_HOST"),
		ServiceToken:      token,
		EncryptionKey:     key,
		Environment:       os.Getenv("CONFIG_SERVICE_ENVIRONMENT"),
	}, nil
}

// EnvOrFile returns the value of the environment variable name, or, when the
// variable name+"_FILE" is set, the contents of the file it points to (for
// example a Docker or Kubernetes secret). A variable is "set" when it is
// non-empty.
//
// Setting both name and name+"_FILE" is an error and the file is not read.
// Trailing CR/LF is removed from file contents (nothing else is trimmed); a
// file that is empty after that is an error. The value of name itself is
// returned as is. When neither is set, EnvOrFile returns "" and a nil error.
// A file read error wraps the underlying error (errors.Is works). Errors never
// contain the value or the file contents.
func EnvOrFile(name string) (string, error) {
	val, path := os.Getenv(name), os.Getenv(name+"_FILE")
	if val != "" && path != "" {
		return "", errors.New("configsdk: " + name + " and " + name + "_FILE are mutually exclusive")
	}
	if path == "" {
		return val, nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", fmt.Errorf("configsdk: read %s_FILE: %w", name, err)
	}
	s := strings.TrimRight(string(b), "\r\n")
	if s == "" {
		return "", errors.New("configsdk: " + name + "_FILE is empty")
	}
	return s, nil
}
