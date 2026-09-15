package main

import (
	"context"
	"fmt"

	"go.uber.org/zap"

	apicore "github.com/tareksalem/falak/api/core"
	apigrpc "github.com/tareksalem/falak/api/grpc"
	"github.com/tareksalem/falak/node"
)

// startAPIServer wires the gRPC + HTTP API server on top of the running
// node. Returns (nil, nil) when the operator disabled the API surface
// (--api-disable or empty --api-listen). The caller is responsible for
// calling Stop() during shutdown.
//
// When sec is non-nil the M2 security posture is enabled: TLS + bearer-token
// authn/authz + mutation audit, and a bootstrap-admin token is minted to disk.
// A nil sec keeps the plaintext, unauthenticated local/dev default so existing
// callers are unaffected.
func startAPIServer(ctx context.Context, n *node.Node, listen string, disable bool, logger *zap.Logger, sec *apiSecurityConfig) (*apigrpc.Server, error) {
	if disable || listen == "" {
		logger.Info("api server disabled (set --api-listen to enable)")
		return nil, nil
	}

	// M2 safe default: warn loudly if a plaintext, unauthenticated API is bound
	// to a routable (non-loopback) address — that is exactly the "stranger owns
	// :9090" footgun. Secure mode (TLS + token authz) is exempt.
	if sec == nil && !isLoopbackBind(listen) {
		logger.Warn("API is bound to a NON-LOOPBACK address WITHOUT security — "+
			"it is plaintext and unauthenticated, reachable from the network. "+
			"Bind 127.0.0.1 (default) or enable --api-secure.",
			zap.String("addr", listen))
	}

	facade := node.NewAPIFacade(n)
	svcFacade := node.NewAPIServiceFacade(n)

	c := apicore.New(facade,
		apicore.WithLogger(logger.Named("api")),
		apicore.WithServices(svcFacade),
	)

	serverOpts := []apigrpc.ServerOption{
		apigrpc.WithAddr(listen),
		apigrpc.WithServerLogger(logger.Named("api")),
	}
	if sec != nil {
		secOpts, err := secureAPIServerOptions(n, sec)
		if err != nil {
			return nil, err
		}
		serverOpts = append(serverOpts, secOpts...)
	}

	srv := apigrpc.NewServer(c, serverOpts...)

	if sec != nil {
		caPath, err := writeAPICACert(n, sec)
		if err != nil {
			return nil, err
		}
		tokenPath, err := mintBootstrapAdminToken(n, sec)
		if err != nil {
			return nil, err
		}
		logger.Warn("api security enabled: TLS + bearer-token authz",
			zap.String("ca_cert", caPath),
			zap.String("bootstrap_token", tokenPath))
		logger.Info("configure the CLI against this secure daemon",
			zap.String("hint", fmt.Sprintf(
				"falak config set-context secure --endpoint %s --ca-cert %s --token \"$(cat %s)\" --set-current",
				listen, caPath, tokenPath)))
	}

	if err := srv.Start(ctx); err != nil {
		return nil, err
	}
	// Use the resolved addr from the server — Start may have walked the
	// port forward when the requested one was already bound.
	logger.Info("api server listening", zap.String("addr", srv.Addr()))
	return srv, nil
}
