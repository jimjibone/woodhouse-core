package main

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"mime"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	_ "time/tzdata" // The update window's zones, on a host with no zoneinfo.

	"github.com/improbable-eng/grpc-web/go/grpcweb"
	"github.com/jimjibone/log"
	clientsapi "github.com/jimjibone/woodhouse-api/go/v2/clients"
	localapi "github.com/jimjibone/woodhouse-api/go/v2/local"
	"github.com/jimjibone/woodhouse-api/schema"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/clients"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/config"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/core"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/history"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/installer"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/internal/auth"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/internal/limits"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/internal/pairtoken"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/internal/yamlfile"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/local"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/system"
	"github.com/jimjibone/woodhouse-core/cmd/woodhouse-core/users"
	"github.com/jimjibone/woodhouse-core/discovery"
	"github.com/jimjibone/woodhouse-core/shared/cert"
	"github.com/jimjibone/woodhouse-core/shared/paths"
	"github.com/jimjibone/woodhouse-core/shared/stores"
	"github.com/jimjibone/woodhouse-core/webui"
	"github.com/urfave/cli/v2"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
)

func main() {
	app := &cli.App{
		Name:                 "woodhouse-core",
		Usage:                "Runs the woodhouse core",
		EnableBashCompletion: true,
		Flags: []cli.Flag{
			&cli.StringFlag{
				Name:      "config",
				Usage:     "Load configuration from `FILE`",
				EnvVars:   []string{"WOODHOUSE_CONFIG"},
				Value:     "woodhouse.yaml",
				TakesFile: true,
			},
			&cli.StringFlag{
				Name:      "config-dir",
				Usage:     "Configuration directory",
				EnvVars:   []string{"WOODHOUSE_CONFIG_DIR"},
				Value:     "woodhouse.db",
				TakesFile: true,
			},
			&cli.BoolFlag{
				Name:    "debug",
				Aliases: []string{"v"},
				Usage:   "Enable debug logging",
			},
			&cli.BoolFlag{
				Name:    "appliance",
				Usage:   "Appliance mode: the first admin is created by the device agent, not by the first login",
				EnvVars: []string{"WOODHOUSE_APPLIANCE"},
			},
			&cli.StringFlag{
				Name:      "local-socket",
				Usage:     "Serve local-only services (device bootstrap) on the unix socket at `PATH`",
				EnvVars:   []string{"WOODHOUSE_LOCAL_SOCKET"},
				TakesFile: true,
			},
			&cli.StringFlag{
				Name:      "container-socket",
				Usage:     "Run installed clients with the podman or Docker engine at unix socket `PATH` (default: look for rootless podman, then Docker)",
				EnvVars:   []string{"WOODHOUSE_CONTAINER_SOCKET"},
				TakesFile: true,
			},
			&cli.StringFlag{
				Name:      "agent-socket",
				Usage:     "Forward system management (SystemService) to the woodhouse-os agent at unix socket `PATH`",
				EnvVars:   []string{"WOODHOUSE_AGENT_SOCKET"},
				TakesFile: true,
			},
		},
		Before: func(args *cli.Context) error {
			// Setup logging.
			if args.Bool("debug") {
				log.SetOptions(log.WithMinLevel(log.DebugLevel))
			} else {
				log.SetOptions(log.WithMinLevel(log.InfoLevel))
			}

			log.Infof("woodhouse is starting")

			// Load the config.
			configPath := paths.AbsPathify(args.String("config"))
			config.SetPath(configPath)
			if _, err := os.Stat(configPath); !os.IsNotExist(err) {
				log.Infof("loading config from %s", configPath)
				err := yamlfile.LoadFile(&config.LoadedConfig, configPath)
				if err != nil {
					return fmt.Errorf("failed to load config: %w", err)
				}
			} else {
				log.Infof("using default config")
				// Written below, after Verify has filled in the defaults it
				// derives. Saving here would persist an empty instance-name.
				config.LoadedConfig.Changed = true
			}
			if err := config.LoadedConfig.Verify(); err != nil {
				return fmt.Errorf("failed to load config: %w", err)
			}
			if config.LoadedConfig.Changed {
				log.Infof("saving config to %s", configPath)
				if err := config.Save(); err != nil {
					return fmt.Errorf("failed to save config: %w", err)
				}
			}
			log.Infof("instance name is %q", config.InstanceName())
			return nil
		},
		After: func(args *cli.Context) error {
			// Save the config if it has changed. Runtime changes save
			// themselves as they happen, so this is only a backstop.
			if config.LoadedConfig.Changed {
				log.Infof("saving config to %s", config.Path())
				if err := config.Save(); err != nil {
					return fmt.Errorf("failed to save config: %w", err)
				}
			}

			log.Infof("woodhouse finished")

			return nil
		},
		Action: func(args *cli.Context) error {
			// Create a context for the background goroutines started below
			// (e.g. the web cert manager's renewal loop).
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()

			// Try to listen on the selected server addresses.
			apiLis, err := net.Listen("tcp", config.LoadedConfig.Server.ApiAddr)
			if err != nil {
				return fmt.Errorf("failed to listen on api addr: %w", err)
			}
			webLis, err := net.Listen("tcp", config.LoadedConfig.Server.WebAddr)
			if err != nil {
				return fmt.Errorf("failed to listen on http addr: %w", err)
			}

			// Create the config store.
			store := stores.NewFSStore(args.Path("config-dir"))

			// State written by v1 cannot be read by v2, so it is wiped once
			// before any manager loads it.
			if err := core.WipeV1State(store); err != nil {
				return fmt.Errorf("failed to wipe v1 state: %w", err)
			}

			// Create the cert manager, used for the gRPC server's pinned leaf
			// certificate.
			certManager, err := cert.NewCertManager(store)
			if err != nil {
				return fmt.Errorf("failed to create cert manager: %s", err)
			}

			// Create the web cert manager, which runs in the background to
			// renew the CA-signed chain for the web server.
			webCertManager, err := cert.NewWebCertManager(store)
			if err != nil {
				return fmt.Errorf("failed to create web cert manager: %s", err)
			}
			go webCertManager.Run(ctx)

			clientJwtManager, err := clients.NewJWTManager(store)
			if err != nil {
				return fmt.Errorf("failed to create client jwt manager: %s", err)
			}
			defer clientJwtManager.Close()

			clientManager, err := core.NewClientManager(store)
			if err != nil {
				return fmt.Errorf("failed to create client manager: %s", err)
			}
			defer clientManager.Close()

			// Pairing is human-paced: the 32-slot pool with 3-min expiry
			// needs ~11/min sustained to monopolize, so 3/min per source
			// makes that impossible from one address.
			pairLimits := limits.NewIPRate(limits.IPRateConfig{PerMin: 3, Burst: 5, Penalty: 3})
			// wh bridges keepalive-ping every 5s and several can share one
			// source IP; this supports ~20 bridges per IP with headroom.
			pingLimits := limits.NewIPRate(limits.IPRateConfig{PerMin: 240, Burst: 60})
			clientAuthService := clients.NewAuthService(certManager, clientJwtManager, clientManager, pairLimits, pingLimits)
			// Install tokens for clients installed by core. The installer
			// issues them and shares this store with the pairing service.
			pairTokens := pairtoken.New()
			clientAuthService.SetPairTokens(pairTokens)

			deviceManager, err := core.NewDeviceManager(store)
			if err != nil {
				return fmt.Errorf("failed to create device manager: %s", err)
			}
			defer deviceManager.Close()

			favoritesManager := core.NewFavoritesManager(store, deviceManager)
			defer favoritesManager.Close()

			groupManager, err := core.NewGroupManager(store, deviceManager)
			if err != nil {
				return fmt.Errorf("failed to create group manager: %s", err)
			}
			defer groupManager.Close()

			zoneManager, err := core.NewZoneManager(store, deviceManager)
			if err != nil {
				return fmt.Errorf("failed to create zone manager: %s", err)
			}
			defer zoneManager.Close()

			userManager, err := core.NewUserManager(store)
			if err != nil {
				return fmt.Errorf("failed to create user manager: %s", err)
			}
			defer userManager.Close()

			// After the user manager: it watches for user removals so a
			// deleted account's read state does not outlive it.
			notificationManager, err := core.NewNotificationManager(store, userManager)
			if err != nil {
				return fmt.Errorf("failed to create notification manager: %s", err)
			}
			defer notificationManager.Close()

			deviceNotifier := core.NewDeviceNotifier(deviceManager, notificationManager)
			defer deviceNotifier.Close()

			inviteManager, err := core.NewInviteManager(store, userManager)
			if err != nil {
				return fmt.Errorf("failed to create invite manager: %s", err)
			}
			defer inviteManager.Close()

			userJwtManager, err := users.NewJWTManager(store)
			if err != nil {
				return fmt.Errorf("failed to create user jwt manager: %s", err)
			}
			defer userJwtManager.Close()
			loginLimits := limits.NewLogin(limits.Config{})
			userAuthService := users.NewAuthService(userManager, inviteManager, userJwtManager, loginLimits)
			appliance := args.Bool("appliance")
			if appliance {
				userAuthService.DisableFirstLoginAdmin()
				log.Infof("appliance mode: first login will not create an admin")
			}

			// Broadcast our existence. This is created before the services
			// because the settings manager renames the advertisement live when
			// a user changes the instance name.
			//
			// The TXT record carries the API certificate fingerprint, and the
			// setup flag while an appliance is waiting for its first admin.
			// Subscribe to user changes before reading the admin state for the
			// initial record, so no change between the two is missed.
			apiCertDER := certManager.Cert().Certificate[0]
			discoveryTXT := func() []string {
				return discovery.TXT(apiCertDER, appliance, userManager.HasAnAdmin())
			}
			userUpdates := userManager.GetUserUpdates()
			broadcaster, err := discovery.NewBroadcaster(config.InstanceName(), apiLis.Addr(), discoveryTXT())
			if err != nil {
				userUpdates.Close()
				return fmt.Errorf("failed to create broadcaster: %w", err)
			}
			defer broadcaster.Shutdown()

			// Deferred after the broadcaster's Shutdown so it runs first: the
			// watcher is stopped before the broadcaster goes away.
			stopTXTWatcher := watchDiscoveryTXT(userUpdates, broadcaster, discoveryTXT, txtRetryDelay)
			defer stopTXTWatcher()

			settingsManager := core.NewSettingsManager(broadcaster)

			// System management is forwarded to the woodhouse-os agent. The
			// service is registered either way (the authorization policy
			// expects every RPC it names to exist); without an agent every
			// call fails with UNAVAILABLE.
			var agentClient localapi.AgentServiceClient
			if path := args.String("agent-socket"); path != "" {
				conn, err := grpc.NewClient("unix://"+path, grpc.WithTransportCredentials(insecure.NewCredentials()))
				if err != nil {
					return fmt.Errorf("failed to create agent client: %w", err)
				}
				defer conn.Close()
				agentClient = localapi.NewAgentServiceClient(conn)
			}
			systemService := system.New(agentClient)

			// History is not essential, so a database that cannot be opened
			// costs the history, not the core. The service is registered
			// either way, see history.DisabledService.
			var historyServer clientsapi.HistoryServiceServer = history.DisabledService{}
			if historyConfig := config.LoadedConfig.History; !historyConfig.Enabled {
				log.Infof("history is disabled")
			} else {
				retention := history.Retention{
					Raw:      historyConfig.Retention.Raw,
					Rollup1m: historyConfig.Retention.Rollup1m,
					Rollup1h: historyConfig.Retention.Rollup1h,
					States:   historyConfig.Retention.States,
					Events:   historyConfig.Retention.Events,
					Actions:  historyConfig.Retention.Actions,
				}
				dbPath := filepath.Join(paths.AbsPathify(args.Path("config-dir")), history.FileName)
				historyStore, err := history.Open(dbPath)
				if err != nil {
					log.Errorf("history is unavailable, failed to open %s: %s", dbPath, err)
				} else {
					defer historyStore.Close()
					recorder, err := history.NewRecorder(historyStore, deviceManager, history.RecorderOptions{
						Retention:  retention,
						OriginName: history.NewOriginNamer(userManager, clientManager, groupManager),
					})
					if err != nil {
						log.Errorf("history is unavailable, failed to start the recorder: %s", err)
					} else {
						defer recorder.Close()
						historyServer = history.NewService(historyStore, zoneManager, retention)
					}
				}
			}

			// Create the gRPC server.
			creds := credentials.NewServerTLSFromCert(certManager.Cert())
			authInterceptor := NewAuthInterceptor(clientJwtManager, userJwtManager, clientManager, userManager)

			// Clients, users and reactors, and the web UI through grpc-web, all
			// reach this server. The schema version is checked first so a stale
			// peer is told to upgrade whether or not it is authenticated.
			schemaVersion := schema.MustLoad().Version
			schemaInterceptor := NewSchemaVersionInterceptor(schemaVersion)
			log.Infof("service schema version %d", schemaVersion)
			server := grpc.NewServer(
				grpc.Creds(creds),
				grpc.ChainUnaryInterceptor(schemaInterceptor.Unary(), authInterceptor.Unary()),
				grpc.ChainStreamInterceptor(schemaInterceptor.Stream(), authInterceptor.Stream()),
			)

			// The client installer is not essential either; see
			// installer.DisabledService.
			var installerServer clientsapi.ClientInstallServiceServer = installer.DisabledService{}
			startInstaller := func() {}
			if installerConfig := config.LoadedConfig.Installer; !installerConfig.Enabled {
				log.Infof("client installer is disabled")
			} else {
				if socket := args.String("container-socket"); socket != "" {
					installerConfig.ContainerSocket = socket
				}
				keys, err := installer.LoadTrustedKeys(installerConfig.TrustedKeys)
				if err != nil {
					log.Errorf("client installer is unavailable: %s", err)
				} else {
					opts := installer.Options{
						ConfigDir: paths.AbsPathify(args.Path("config-dir")),
						Config:    installerConfig,
						// The same server as the TCP API serves each
						// client's socket.
						Server:  server,
						Tokens:  pairTokens,
						Pairing: clients.NewLifecycle(clientManager, clientJwtManager, deviceManager),
						Keys:    keys,
						// Read each time it is needed, so a change to the
						// window applies without a restart.
						Window: func() config.UpdateWindow {
							w, _ := config.EffectiveUpdateWindow()
							return w
						},
						// Updates that need approval, were applied or were
						// rolled back are notified to admins.
						Notifier: installerNotifier{manager: notificationManager},
					}
					// With an agent (woodhouse-os) the agent applies the
					// client firewall rules; otherwise the web UI shows
					// them for the user to apply by hand.
					if agentClient != nil {
						opts.Firewall = installer.AgentFirewall(agentClient)
						// While the OS is being updated, so are no clients.
						opts.Hold = installer.AgentHold(agentClient)
					}
					installerManager, err := installer.New(opts)
					if err != nil {
						log.Errorf("client installer is unavailable: %s", err)
					} else {
						defer installerManager.Close()
						systemService.SetClientUpdates(installerManager)
						systemService.OnWindowChange(installerManager.WindowChanged)
						// Run serves the client sockets, so it starts once the
						// services are registered.
						startInstaller = func() { go installerManager.Run(ctx) }
						installerServer = installer.NewService(installerManager)
					}
				}
			}

			// Create services.
			clientService := clients.NewClientService(deviceManager, clientManager, clientJwtManager)
			userService := users.NewUserService(deviceManager, favoritesManager, groupManager, zoneManager, notificationManager, userManager, inviteManager, clientManager, settingsManager, clientJwtManager, userJwtManager)

			// Register services.
			clientsapi.RegisterAuthServiceServer(server, clientAuthService)
			clientsapi.RegisterClientServiceServer(server, clientService)
			clientsapi.RegisterUserServiceServer(server, userService)
			clientsapi.RegisterUserAuthServiceServer(server, userAuthService)
			clientsapi.RegisterSystemServiceServer(server, systemService)
			clientsapi.RegisterHistoryServiceServer(server, historyServer)
			clientsapi.RegisterClientInstallServiceServer(server, installerServer)

			// Cross-check the authorization policy against what was actually
			// registered above. Stale entries for removed RPCs are dead data
			// that reads like a live capability, and a new RPC with no policy
			// entry fails closed silently — both are startup errors, not
			// something to discover in a later audit.
			var registeredMethods []string
			for name, info := range server.GetServiceInfo() {
				for _, method := range info.Methods {
					registeredMethods = append(registeredMethods, "/"+name+"/"+method.Name)
				}
			}
			if err := auth.VerifyPolicyCoverage(registeredMethods); err != nil {
				return fmt.Errorf("authorization policy: %w", err)
			}

			// Server reflection lets any peer that completes TLS enumerate the
			// full service schema, before authenticating. Only useful for
			// debugging tools.
			// log.Warnf("gRPC server reflection enabled: the API schema is readable by any peer that completes TLS")
			// reflection.Register(server)

			startInstaller()
			// Sends the update window to the agent, retrying in the
			// background; it does not wait for it.
			go systemService.Run(ctx)

			// Run the gRPC server.
			serverErr := make(chan error, 1)
			go func() {
				log.Infof("api server ready at grpc://%s", apiLis.Addr())
				if err := server.Serve(apiLis); err != nil {
					serverErr <- fmt.Errorf("grpc server: %w", err)
				}
				server.GracefulStop()
			}()

			// Serve local-only services on a unix socket, if asked. These have
			// no auth interceptor: only processes that can open the socket
			// (owner-only permissions) reach them.
			localErr := make(chan error, 1)
			if path := args.String("local-socket"); path != "" {
				localLis, err := listenUnix(path)
				if err != nil {
					return fmt.Errorf("failed to listen on local socket: %w", err)
				}
				localServer := grpc.NewServer()
				localapi.RegisterBootstrapServiceServer(localServer, local.NewBootstrapService(
					userManager, settingsManager, loginLimits, apiLis.Addr(), webLis.Addr(), apiCertDER))
				defer localServer.Stop()
				go func() {
					log.Infof("local server ready at unix://%s", path)
					if err := localServer.Serve(localLis); err != nil {
						localErr <- fmt.Errorf("local server: %w", err)
					}
				}()
			}

			// Run the web server with grpc-web support.
			webServerErr := make(chan error, 1)
			go func() {
				wrappedServer := grpcweb.WrapServer(server)
				mux := http.NewServeMux()
				buildfs, err := fs.Sub(webui.Content, "build")
				if err != nil {
					panic(err)
				}
				mux.HandleFunc("/", func(rw http.ResponseWriter, r *http.Request) {
					// Send all other requests to the index page as we're serving a
					// single page application.
					filename := "index.html"
					f, err := buildfs.Open("index.html")
					if err != nil {
						panic(err)
					}
					ctype := mime.TypeByExtension(filepath.Ext(filename))
					rw.Header().Set("Content-Type", ctype)
					_, err = io.Copy(rw, f)
					if err != nil {
						panic(err)
					}
				})
				mux.Handle("/manifest.json", http.FileServer(http.FS(buildfs)))
				mux.Handle("/service-worker.js", http.FileServer(http.FS(buildfs)))
				mux.Handle("/favicon.png", http.FileServer(http.FS(buildfs)))
				mux.Handle("/favicon-128.png", http.FileServer(http.FS(buildfs)))
				mux.Handle("/favicon-256.png", http.FileServer(http.FS(buildfs)))
				mux.Handle("/favicon-512.png", http.FileServer(http.FS(buildfs)))
				mux.Handle("/apple-touch-icon.png", http.FileServer(http.FS(buildfs)))
				mux.Handle("/_app/", http.FileServer(http.FS(buildfs)))
				mux.HandleFunc("/api/login", userAuthService.LoginWeb)
				mux.HandleFunc("/api/refresh", userAuthService.RefreshWeb)
				mux.HandleFunc("/api/logout", userAuthService.LogoutWeb)
				// Deliberately unauthenticated: a new device has no session
				// yet, and the CA certificate is not a secret (it's the
				// thing being handed out for a device to trust).
				mux.HandleFunc("GET /api/trust/ca.crt", func(res http.ResponseWriter, req *http.Request) {
					res.Header().Set("Content-Type", "application/x-x509-ca-cert")
					res.Header().Set("Content-Disposition", `attachment; filename="woodhouse-ca.crt"`)
					res.Header().Set("Cache-Control", "no-store")
					res.Write(webCertManager.CAPEM())
				})
				// Also deliberately unauthenticated, for the same reason.
				mux.HandleFunc("GET /api/trust/info", func(res http.ResponseWriter, req *http.Request) {
					data, err := json.Marshal(webCertManager.Info())
					if err != nil {
						http.Error(res, "internal error", http.StatusInternalServerError)
						return
					}
					res.Header().Set("Content-Type", "application/json")
					res.Header().Set("Cache-Control", "no-store")
					res.Write(data)
				})
				// Note that we don't strip the last `/` from the api path as
				// this is required to remain a valid gRPC method call (all must
				// start with `/`).
				mux.Handle("/api/", http.StripPrefix("/api", http.HandlerFunc(func(res http.ResponseWriter, req *http.Request) {
					if wrappedServer.IsGrpcWebRequest(req) || wrappedServer.IsAcceptableGrpcCorsRequest(req) {
						wrappedServer.ServeHTTP(res, req)
						return
					}
					http.NotFound(res, req)
				})))

				httpServer := &http.Server{
					Handler: mux,
					TLSConfig: &tls.Config{
						GetCertificate: webCertManager.GetCertificate,
						MinVersion:     tls.VersionTLS12,
					},
				}
				log.Infof("web server ready at https://%s", webLis.Addr())
				if err := httpServer.ServeTLS(webLis, "", ""); err != nil {
					webServerErr <- fmt.Errorf("web server: %w", err)
				}
			}()

			// Wait for exit.
			sig := make(chan os.Signal, 3)
			signal.Notify(sig, os.Interrupt, syscall.SIGTERM, syscall.SIGINT)
			select {
			case err := <-serverErr:
				return err
			case err := <-webServerErr:
				return err
			case err := <-localErr:
				return err
			case <-sig:
				log.Infof("exiting...")
			}

			return nil
		},
	}

	err := app.Run(os.Args)
	if err != nil {
		log.Fatalln(err)
	}
}

// listenUnix listens on a unix socket readable and writable only by this
// user, replacing a stale socket left by an earlier run.
func listenUnix(path string) (net.Listener, error) {
	if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	old := syscall.Umask(0o177)
	lis, err := net.Listen("unix", path)
	syscall.Umask(old)
	if err != nil {
		return nil, err
	}
	return lis, nil
}
