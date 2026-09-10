// Package grpc provides the gRPC transport layer for the Falak API.
// It delegates all business logic to api/core.Core and handles only
// marshaling, authentication, and server lifecycle.
package grpc

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strconv"
	"sync"
	"syscall"

	gwruntime "github.com/grpc-ecosystem/grpc-gateway/v2/runtime"
	"go.uber.org/zap"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/reflection"

	"github.com/tareksalem/falak/api/core"
	falakhttp "github.com/tareksalem/falak/api/http"
	pb "github.com/tareksalem/falak/api/proto/v1alpha1pb"
)

// DefaultMaxPortRetries is how many ports the API server walks forward
// when its requested port is already bound. Set to 0 to disable the
// retry behavior (strict-bind mode for production).
const DefaultMaxPortRetries = 20

// Server is the top-level API server. It multiplexes gRPC and HTTP on
// a single port via content-type sniffing (gRPC uses HTTP/2 with
// application/grpc content-type).
type Server struct {
	core           *core.Core
	grpcServer     *grpc.Server
	httpMux        *http.ServeMux
	logger         *zap.Logger
	addr           string
	maxPortRetries int
	tlsConfig      *tls.Config

	// gwConn is the loopback gRPC client the REST gateway dials back
	// through, so REST requests traverse the SAME interceptor chain
	// (authn/authz/audit) as native gRPC instead of the in-process
	// dispatch that bypasses it. Built in Start (needs the resolved addr).
	gwConn *grpc.ClientConn

	mu     sync.Mutex
	ctx    context.Context
	cancel context.CancelFunc
}

// ServerOption configures a Server.
type ServerOption func(*Server)

// WithAddr sets the listen address (e.g. ":9090").
func WithAddr(addr string) ServerOption {
	return func(s *Server) { s.addr = addr }
}

// WithServerLogger sets the logger.
func WithServerLogger(logger *zap.Logger) ServerOption {
	return func(s *Server) { s.logger = logger }
}

// WithGRPCOptions passes additional gRPC server options (interceptors, etc).
func WithGRPCOptions(opts ...grpc.ServerOption) ServerOption {
	return func(s *Server) {
		s.grpcServer = grpc.NewServer(opts...)
	}
}

// WithMaxPortRetries overrides DefaultMaxPortRetries. Pass 0 to disable
// the auto port-shift behavior (strict-bind: fail immediately if the
// requested port is in use). The default is suitable for dev/test; set
// to 0 for production deployments where a load balancer expects a fixed
// port.
func WithMaxPortRetries(n int) ServerOption {
	return func(s *Server) { s.maxPortRetries = n }
}

// WithTLSConfig enables TLS on the API listener (M2). The config's Certificates
// must carry the node's server leaf (chaining to the cluster CA). Setting TLS
// also FORCES maxPortRetries=0: the server cert SANs and the client's dialed
// endpoint both assume a known port, so silently walking the port (Vite-style)
// would break the SAN/endpoint contract. h2 is negotiated via ALPN.
func WithTLSConfig(cfg *tls.Config) ServerOption {
	return func(s *Server) {
		s.tlsConfig = cfg
		if cfg != nil {
			s.maxPortRetries = 0
		}
	}
}

// NewServer creates a new API server backed by the given Core.
func NewServer(c *core.Core, opts ...ServerOption) *Server {
	s := &Server{
		core:           c,
		logger:         zap.NewNop(),
		addr:           ":9090",
		httpMux:        http.NewServeMux(),
		maxPortRetries: DefaultMaxPortRetries,
	}
	for _, opt := range opts {
		opt(s)
	}
	if s.grpcServer == nil {
		s.grpcServer = grpc.NewServer()
	}

	// Register gRPC services.
	pb.RegisterCapsuleServiceServer(s.grpcServer, &capsuleService{core: c})
	pb.RegisterClusterServiceServer(s.grpcServer, &clusterService{core: c})
	pb.RegisterSystemServiceServer(s.grpcServer, &systemService{core: c})
	pb.RegisterServiceServiceServer(s.grpcServer, &serviceService{core: c})
	pb.RegisterNodeServiceServer(s.grpcServer, &nodeService{core: c})

	// Enable gRPC reflection for debugging (grpcurl, grpcui).
	reflection.Register(s.grpcServer)

	// Register HTTP health endpoints.
	s.httpMux.HandleFunc("/healthz", s.handleHealthz)
	s.httpMux.HandleFunc("/readyz", s.handleReadyz)

	// SSE streaming endpoints (exact paths win over the prefix handler
	// below, so /v1alpha1/watch keeps routing to SSE).
	sse := falakhttp.NewSSEHandler(c, s.logger.Named("sse"))
	sse.RegisterRoutes(s.httpMux)

	// NOTE: the /v1alpha1/* REST gateway is mounted in Start(), not here,
	// because it dials back through the loopback gRPC server (so REST
	// traverses the same interceptor chain as gRPC) and that requires the
	// resolved listen address, which is only known after the bind.

	return s
}

// registerGateway builds the grpc-gateway mux dialing BACK through the local
// gRPC server over loopback, and mounts it at /v1alpha1/*. Dialing back (vs.
// the old in-process RegisterXServiceHandlerServer) is what makes REST requests
// traverse the identical authn/authz/audit interceptor chain as native gRPC:
// grpc-gateway forwards the incoming HTTP Authorization header to gRPC metadata,
// so the caller's bearer token reaches the interceptors unchanged.
func (s *Server) registerGateway(ctx context.Context) error {
	conn, err := s.dialLoopback(ctx)
	if err != nil {
		return fmt.Errorf("api gateway: dial loopback: %w", err)
	}
	s.gwConn = conn

	gwmux := gwruntime.NewServeMux()
	regs := []struct {
		name string
		fn   func(context.Context, *gwruntime.ServeMux, *grpc.ClientConn) error
	}{
		{"capsule", pb.RegisterCapsuleServiceHandler},
		{"cluster", pb.RegisterClusterServiceHandler},
		{"system", pb.RegisterSystemServiceHandler},
		{"service", pb.RegisterServiceServiceHandler},
		{"node", pb.RegisterNodeServiceHandler},
	}
	for _, r := range regs {
		if err := r.fn(ctx, gwmux, conn); err != nil {
			return fmt.Errorf("api gateway: register %s handler: %w", r.name, err)
		}
	}

	// Catch-all for REST routes. Exact SSE/health paths registered above
	// still win over this prefix handler.
	s.httpMux.Handle("/v1alpha1/", gwmux)
	return nil
}

// dialLoopback opens the gateway's client connection to the server's own
// listen address. In TLS mode it trusts exactly the server's presented leaf
// (added to a private root pool, ServerName "localhost" — a SAN on the leaf),
// so no CA material has to be threaded in and verification is real, not
// skipped. In plaintext mode it uses insecure transport creds (grpc still
// speaks HTTP/2, which the h2c handler accepts). The dial is lazy, so it is
// fine that serve() has not started yet.
func (s *Server) dialLoopback(_ context.Context) (*grpc.ClientConn, error) {
	target := loopbackTarget(s.addr)

	var creds credentials.TransportCredentials
	if s.tlsConfig != nil {
		pool := x509.NewCertPool()
		for _, c := range s.tlsConfig.Certificates {
			for _, der := range c.Certificate {
				if crt, perr := x509.ParseCertificate(der); perr == nil {
					pool.AddCert(crt)
				}
			}
		}
		creds = credentials.NewTLS(&tls.Config{RootCAs: pool, ServerName: "localhost"})
	} else {
		creds = insecure.NewCredentials()
	}

	return grpc.NewClient(target, grpc.WithTransportCredentials(creds))
}

// loopbackTarget turns the server's listen address into a concrete loopback
// dial target: a wildcard/empty host (":9090", "0.0.0.0:9090", "[::]:9090")
// becomes 127.0.0.1, since the gateway always dials the local process.
func loopbackTarget(addr string) string {
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return addr
	}
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1"
	}
	return net.JoinHostPort(host, port)
}

// Start begins serving on the configured address. It multiplexes gRPC
// and HTTP on the same port by inspecting the content-type header.
//
// If the requested port is already in use and maxPortRetries > 0, the
// server walks the port forward (Vite-style) up to maxPortRetries times
// before giving up. Server.Addr() returns the actually-bound address.
func (s *Server) Start(ctx context.Context) error {
	s.ctx, s.cancel = context.WithCancel(ctx)

	lis, resolvedAddr, err := listenWithRetry(s.addr, s.maxPortRetries, s.logger)
	if err != nil {
		return err
	}
	s.addr = resolvedAddr

	// Mount the REST gateway now that the bound address is known. It dials
	// back through this same address so REST enforces the same auth as gRPC.
	if err := s.registerGateway(s.ctx); err != nil {
		lis.Close()
		return err
	}

	s.logger.Info("api server starting",
		zap.String("addr", s.addr))

	// Multiplex gRPC and HTTP on a single port. Without TLS we need
	// H2C (HTTP/2 cleartext) so gRPC clients can negotiate HTTP/2 —
	// otherwise the standard net/http server only accepts HTTP/1.1
	// and gRPC clients see "frame too large" on the server preface.
	muxHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.ProtoMajor == 2 && r.Header.Get("Content-Type") == "application/grpc" {
			s.grpcServer.ServeHTTP(w, r)
		} else {
			s.httpMux.ServeHTTP(w, r)
		}
	})
	// TLS path: serve over ALPN (h2 for gRPC, http/1.1 for REST) — no h2c
	// wrapper, since HTTP/2 rides the TLS ALPN negotiation. Plaintext path
	// (loopback/dev): keep H2C so gRPC clients can still negotiate HTTP/2.
	var httpServer *http.Server
	var serve func() error
	if s.tlsConfig != nil {
		cfg := s.tlsConfig.Clone()
		if len(cfg.NextProtos) == 0 {
			cfg.NextProtos = []string{"h2", "http/1.1"}
		}
		httpServer = &http.Server{Handler: muxHandler, TLSConfig: cfg}
		// Certificates come from TLSConfig; ServeTLS with empty file args uses
		// them and auto-enables HTTP/2 for the "h2" ALPN proto.
		serve = func() error { return httpServer.ServeTLS(lis, "", "") }
		s.logger.Info("api server: TLS enabled (ALPN h2)")
	} else {
		httpServer = &http.Server{Handler: h2c.NewHandler(muxHandler, &http2.Server{})}
		serve = func() error { return httpServer.Serve(lis) }
	}

	go func() {
		if err := serve(); err != nil && err != http.ErrServerClosed {
			s.logger.Error("api server error", zap.Error(err))
		}
	}()

	// Graceful shutdown on context cancellation.
	go func() {
		<-s.ctx.Done()
		s.logger.Info("api server draining")
		s.grpcServer.GracefulStop()
		httpServer.Close()
		if s.gwConn != nil {
			s.gwConn.Close()
		}
		s.logger.Info("api server stopped")
	}()

	return nil
}

// Stop shuts down the server gracefully.
func (s *Server) Stop() {
	if s.cancel != nil {
		s.cancel()
	}
}

// Addr returns the configured listen address.
func (s *Server) Addr() string {
	return s.addr
}

// --- HTTP health handlers ------------------------------------------------

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	if err := s.core.Healthz(); err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"status":"ok"}`))
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	if err := s.core.Readyz(); err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
	w.Write([]byte(`{"status":"ok"}`))
}

// listenWithRetry binds the requested addr. When the port is already in
// use it walks forward up to maxRetries additional ports, returning the
// listener bound to the first free port. A non-EADDRINUSE error fails
// immediately. When the port shifts, a WARN log records both the
// requested and the actually-bound addresses so operators see it.
//
// addr forms not in host:port shape (e.g. unix sockets, or a port the
// stdlib can't parse) bypass the retry and call net.Listen verbatim.
func listenWithRetry(addr string, maxRetries int, logger *zap.Logger) (net.Listener, string, error) {
	host, portStr, splitErr := net.SplitHostPort(addr)
	port, parseErr := strconv.Atoi(portStr)
	if splitErr != nil || parseErr != nil || port == 0 || maxRetries <= 0 {
		// Either unparseable, port 0 (kernel-assigned), or retries
		// disabled — single attempt, propagate the raw error.
		lis, err := net.Listen("tcp", addr)
		if err != nil {
			return nil, addr, fmt.Errorf("api server: listen on %s: %w", addr, err)
		}
		return lis, addr, nil
	}

	var lastErr error
	for i := 0; i <= maxRetries; i++ {
		tryAddr := net.JoinHostPort(host, strconv.Itoa(port+i))
		lis, err := net.Listen("tcp", tryAddr)
		if err == nil {
			if i > 0 && logger != nil {
				logger.Warn("api port shifted (requested port in use)",
					zap.String("requested", addr),
					zap.String("bound", tryAddr),
					zap.Int("offset", i))
			}
			return lis, tryAddr, nil
		}
		if !isAddrInUseErr(err) {
			return nil, addr, fmt.Errorf("api server: listen on %s: %w", tryAddr, err)
		}
		lastErr = err
	}
	return nil, addr, fmt.Errorf("api server: no free port in range %d-%d on %s: %w",
		port, port+maxRetries, host, lastErr)
}

// isAddrInUseErr reports whether err is the "address already in use"
// syscall error wrapped by the net package.
func isAddrInUseErr(err error) bool {
	return errors.Is(err, syscall.EADDRINUSE)
}
