{
  description = "client installer VM tests: core installs clients via rootless podman and Docker";
  inputs.nixpkgs.url = "github:NixOS/nixpkgs/64ac961a07ffd23b52f06ae9f6e6fc84dad7906e";

  # Binaries are built by ./build-bins.sh into ./bin before the flake is used.
  outputs = { self, nixpkgs }:
    let
      system = "x86_64-linux";
      pkgs = nixpkgs.legacyPackages.${system};

      # Stand-in client: records boots in /data, prints what the sandbox
      # gives it, then idles.
      clientScript = pkgs.writeTextFile {
        name = "testclient";
        executable = true;
        destination = "/bin/testclient";
        text = ''
          #!/bin/sh
          n=$(cat /data/boots 2>/dev/null || echo 0)
          n=$((n+1))
          echo "$n" > /data/boots
          echo "boots=$n"
          echo "args=$*"
          echo "id=$WOODHOUSE_CLIENT_ID"
          echo "addr=$WOODHOUSE_CORE_ADDR"
          echo "pairfile=$WOODHOUSE_PAIR_TOKEN_FILE"
          echo "config=$WOODHOUSE_CLIENT_CONFIG"
          if [ -r "$WOODHOUSE_PAIR_TOKEN_FILE" ]; then
            echo "token_prefix=$(head -c 5 "$WOODHOUSE_PAIR_TOKEN_FILE")"
          else
            echo "token_prefix=none"
          fi
          if [ -S /run/woodhouse/core.sock ]; then echo sock=present; else echo sock=missing; fi
          if touch /run/woodhouse/probe 2>/dev/null; then echo runmount=rw; else echo runmount=ro; fi
          echo "uid=$(id -u) gid=$(id -g)"
          grep CapEff /proc/self/status
          grep NoNewPrivs /proc/self/status
          if touch /rootfs-probe 2>/dev/null; then echo rootfs=rw; else echo rootfs=ro; fi
          if [ -e /dev/ttyS1 ]; then
            if (echo x > /dev/ttyS1) 2>/dev/null; then echo serial=ok; else echo serial=denied; fi
          fi
          echo ready
          exec sleep 2147483647
        '';
      };
      testImage = pkgs.dockerTools.buildLayeredImage {
        name = "testclient";
        tag = "1";
        contents = [ pkgs.pkgsStatic.busybox clientScript ];
        extraCommands = ''
          mkdir -p data tmp
          chmod 1777 tmp
        '';
        fakeRootCommands = ''
          chown 65532:65532 data
          chmod 0755 data
        '';
        config = {
          Entrypoint = [ "/bin/testclient" ];
          Cmd = [ "--store" "/data" ];
          User = "65532:65532";
        };
      };

      # The real Rako bridge, packaged like its Dockerfile does: binary at /,
      # /data owned by the sandbox user, the manifest in a label. The
      # manifest is a copy of woodhouse-rako/woodhouse-client.json.
      rakoManifest = builtins.toJSON (builtins.fromJSON (builtins.readFile ./rako-client.json));
      rakoImage = pkgs.dockerTools.buildLayeredImage {
        name = "woodhouse-rako";
        tag = "0.1.1";
        extraCommands = ''
          cp ${./bin/woodhouse-rako} woodhouse-rako
          chmod 0755 woodhouse-rako
          mkdir -p data
        '';
        fakeRootCommands = ''
          chown 65532:65532 data
          chmod 0755 data
        '';
        config = {
          Entrypoint = [ "/woodhouse-rako" ];
          Cmd = [ "--store" "/data" ];
          User = "65532:65532";
          Labels = { "io.woodhouse.client" = rakoManifest; };
        };
      };

      # The real Tasmota bridge, packaged the same way.
      tasmotaManifest = builtins.toJSON (builtins.fromJSON (builtins.readFile ./tasmota-client.json));
      tasmotaImage = pkgs.dockerTools.buildLayeredImage {
        name = "woodhouse-tasmota";
        tag = "0.1.0";
        extraCommands = ''
          cp ${./bin/woodhouse-tasmota} woodhouse-tasmota
          chmod 0755 woodhouse-tasmota
          mkdir -p data
        '';
        fakeRootCommands = ''
          chown 65532:65532 data
          chmod 0755 data
        '';
        config = {
          Entrypoint = [ "/woodhouse-tasmota" ];
          Cmd = [ "--store" "/data" ];
          User = "65532:65532";
          Labels = { "io.woodhouse.client" = tasmotaManifest; };
        };
      };

      # Stand-in for update tests: the real Rako bridge (so it pairs and stays
      # connected) behind a shell wrapper that records each start and a
      # marker in /data. One image per version; the wrapper text differs, so
      # each has its own digest. "bad" versions never connect: the wrapper
      # leaves a file in /data, then idles instead of running the bridge.
      rakoBin = pkgs.runCommand "woodhouse-rako-bin" { } ''
        mkdir -p $out/bin
        cp ${./bin/woodhouse-rako} $out/bin/woodhouse-rako
        chmod 0755 $out/bin/woodhouse-rako
      '';
      updVersions = {
        "0.1.0" = "ok";
        "0.1.1" = "ok";
        "0.1.2" = "ok";
        "0.1.3" = "bad";
        "0.1.4" = "ok";
        "0.1.5" = "ok";
      };
      mkUpdImage = version: mode:
        let
          wrapper = pkgs.writeTextFile {
            name = "updclient-${version}";
            executable = true;
            destination = "/bin/updclient";
            text = ''
              #!/bin/sh
              echo "updclient version=${version} mode=${mode}"
              echo "${version}" >> /data/boots-log
              [ -e /data/marker ] || echo "created-by-${version}" > /data/marker
              ${if mode == "bad" then ''
                echo bad-ran > /data/bad-ran
                echo "never connecting"
                exec sleep 2147483647
              '' else ''
                exec /bin/woodhouse-rako "$@"
              ''}
            '';
          };
        in pkgs.dockerTools.buildLayeredImage {
          name = "updclient";
          tag = version;
          contents = [ pkgs.pkgsStatic.busybox rakoBin wrapper ];
          extraCommands = ''
            mkdir -p data tmp
            chmod 1777 tmp
          '';
          fakeRootCommands = ''
            chown 65532:65532 data
            chmod 0755 data
          '';
          config = {
            Entrypoint = [ "/bin/updclient" ];
            Cmd = [ "--store" "/data" ];
            User = "65532:65532";
          };
        };
      updEtc = pkgs.lib.mapAttrs'
        (v: m: pkgs.lib.nameValuePair "updclient-image-${v}" { source = mkUpdImage v m; })
        updVersions;

      # The real Shelly bridge, packaged the same way, with avahi running as
      # on woodhouse-os (nix/modules/network.nix) and fake devices.
      shellyBin = pkgs.runCommand "woodhouse-shelly-bin" { } ''
        install -D -m 0755 ${./bin/woodhouse-shelly} $out/bin/woodhouse-shelly
      '';
      shellyImage = pkgs.dockerTools.buildLayeredImage {
        name = "woodhouse-shelly";
        tag = "0.1.0";
        extraCommands = ''
          cp ${./bin/woodhouse-shelly} woodhouse-shelly
          chmod 0755 woodhouse-shelly
          mkdir -p data
        '';
        fakeRootCommands = ''
          chown 65532:65532 data
          chmod 0755 data
        '';
        config = {
          Entrypoint = [ "/woodhouse-shelly" ];
          Cmd = [ "--store" "/data" ];
          User = "65532:65532";
          Labels = { "io.woodhouse.client" = builtins.toJSON (builtins.fromJSON (builtins.readFile ./shelly-client.json)); };
        };
      };
      shellyNode = { pkgs, ... }: {
        imports = [ node ];
        services.avahi = {
          enable = true;
          nssmdns4 = true;
          publish = {
            enable = true;
            addresses = true;
          };
        };
        environment.systemPackages = [ shellyBin pkgs.avahi ];
        environment.etc = {
          "shelly-image".source = shellyImage;
          "shelly-client.json".source = ./shelly-client.json;
          "fake-shelly.py".source = ./fake-shelly.py;
        };
      };

      # The real Zigbee bridge, packaged the same way, with a fake zigbee2mqtt
      # on its own network. The client has the engine's default network
      # (permission "outbound"), so it reaches the fake through the engine's NAT.
      zigbeeBin = pkgs.runCommand "woodhouse-zigbee-bin" { } ''
        install -D -m 0755 ${./bin/woodhouse-zigbee} $out/bin/woodhouse-zigbee
      '';
      zigbeeImage = pkgs.dockerTools.buildLayeredImage {
        name = "woodhouse-zigbee";
        tag = "0.1.0";
        extraCommands = ''
          cp ${./bin/woodhouse-zigbee} woodhouse-zigbee
          chmod 0755 woodhouse-zigbee
          mkdir -p data
        '';
        fakeRootCommands = ''
          chown 65532:65532 data
          chmod 0755 data
        '';
        config = {
          Entrypoint = [ "/woodhouse-zigbee" ];
          Cmd = [ "--store" "/data" ];
          User = "65532:65532";
          Labels = { "io.woodhouse.client" = builtins.toJSON (builtins.fromJSON (builtins.readFile ./zigbee-client.json)); };
        };
      };
      zigbeeNode = { pkgs, ... }: {
        imports = [ node ];
        environment.systemPackages = [ zigbeeBin ];
        environment.etc = {
          "zigbee-image".source = zigbeeImage;
          "zigbee-client.json".source = ./zigbee-client.json;
          "fake-z2m.py".source = ./fake-z2m.py;
        };
      };

      # A client with a companion: the Rako bridge behind a wrapper that also
      # serves a page, and a helper that fetches it. The third helper exits.
      mkCompClient = version:
        let
          wrapper = pkgs.writeTextFile {
            name = "compclient-${version}";
            executable = true;
            destination = "/bin/compclient";
            text = ''
              #!/bin/sh
              echo "compclient version=${version}"
              httpd -p 1883 -h /www
              export WOODHOUSE_CLIENT_CONFIG='{"read_only": true}'
              exec /bin/woodhouse-rako "$@"
            '';
          };
          page = pkgs.writeTextDir "www/index.html" "page-from-client\n";
        in pkgs.dockerTools.buildLayeredImage {
          name = "compclient";
          tag = version;
          contents = [ pkgs.pkgsStatic.busybox rakoBin wrapper page ];
          extraCommands = "mkdir -p data tmp; chmod 1777 tmp";
          fakeRootCommands = "chown 65532:65532 data; chmod 0755 data";
          config = {
            Entrypoint = [ "/bin/compclient" ];
            Cmd = [ "--store" "/data" ];
            User = "65532:65532";
          };
        };
      mkHelper = version:
        let
          script = pkgs.writeTextFile {
            name = "helper-${version}";
            executable = true;
            destination = "/bin/helper";
            text = ''
              #!/bin/sh
              echo "helper version=${version} uid=$(id -u)"
              echo "${version}" >> /data/boots
              [ -e /data/marker ] || echo "created-by-${version}" > /data/marker
              if touch /rootfs-probe 2>/dev/null; then echo rootfs=rw; else echo rootfs=ro; fi
              if touch /run/companion/probe; then echo rundir=rw; else echo rundir=ro; fi
              ${pkgs.lib.optionalString (version == "3") "echo bad > /data/bad-ran; exit 1"}
              trap 'exit 0' TERM
              while true; do
                echo "client=$(wget -T 3 -q -O - "$CLIENT_URL")"
                sleep 2 & wait $!
              done
            '';
          };
        in pkgs.dockerTools.buildLayeredImage {
          name = "helper";
          tag = version;
          contents = [ pkgs.pkgsStatic.busybox script ];
          extraCommands = "mkdir -p data tmp; chmod 1777 tmp";
          fakeRootCommands = "chown 65532:65532 data; chmod 0700 data";
          config = {
            Entrypoint = [ "/bin/helper" ];
            User = "65532:65532";
          };
        };
      companionsNode = { ... }: {
        imports = [ node ];
        environment.etc =
          pkgs.lib.genAttrs' [ "0.1.0" "0.1.1" "0.1.2" ]
            (v: pkgs.lib.nameValuePair "compclient-image-${v}" { source = mkCompClient v; })
          // pkgs.lib.genAttrs' [ "1" "2" "3" ]
            (v: pkgs.lib.nameValuePair "helper-image-${v}" { source = mkHelper v; });
      };
      mkCompanions = engine: pkgs.testers.runNixOSTest {
        name = "client-installer-companions-${engine}";
        globalTimeout = 3600;
        skipTypeCheck = true;
        skipLint = true;
        nodes.machine = companionsNode;
        testScript = "ENGINE = \"${engine}\"\n" + script ./companions.py;
      };

      bins = pkgs.runCommand "installer-test-bins" { } ''
        mkdir -p $out/bin
        cp ${./bin/woodhouse-core} $out/bin/woodhouse-core
        cp ${./bin/whctl} $out/bin/whctl
        cp ${./bin/fakeagent} $out/bin/fakeagent
        cp ${./bin/whcatalogue} $out/bin/whcatalogue
        cp ${./bin/woodhouse-tasmota} $out/bin/woodhouse-tasmota
        chmod +x $out/bin/*
      '';

      node = { config, pkgs, lib, ... }: {
        virtualisation.memorySize = 3072;
        virtualisation.diskSize = 6144;
        virtualisation.cores = 2;
        virtualisation.qemu.options = [ "-chardev" "null,id=tserial" "-serial" "chardev:tserial" ];

        users.groups.woodhouse.gid = 900;
        users.users.woodhouse = {
          isSystemUser = true;
          uid = 900;
          group = "woodhouse";
          extraGroups = [ "dialout" "docker" ];
          home = "/var/lib/woodhouse";
          createHome = true;
          shell = pkgs.bash;
          subUidRanges = [ { startUid = 100000; count = 65536; } ];
          subGidRanges = [ { startGid = 100000; count = 65536; } ];
          linger = true;
        };

        virtualisation.podman.enable = true;
        virtualisation.docker.enable = true;
        virtualisation.containers.registries.insecure = [ "localhost:5000" ];
        systemd.user.sockets.podman.wantedBy = [ "sockets.target" ];
        systemd.user.services.podman-restart.wantedBy = [ "default.target" ];

        services.dockerRegistry = {
          enable = true;
          listenAddress = "127.0.0.1";
          port = 5000;
        };

        services.udev.extraRules = ''
          KERNEL=="ttyS1", GROUP="dialout", MODE="0660"
        '';

        environment.systemPackages = [ bins pkgs.skopeo pkgs.jq pkgs.python3 pkgs.curl ];
        environment.etc = {
          "testclient-image".source = testImage;
          "rako-image".source = rakoImage;
          "rako-client.json".source = ./rako-client.json;
          "tasmota-image".source = tasmotaImage;
          "tasmota-client.json".source = ./tasmota-client.json;
          "installer-test/policy.json".text = builtins.toJSON {
            default = [ { type = "insecureAcceptAnything"; } ];
          };
        } // updEtc;
      };

      # common.py is prepended to each script.
      script = name: builtins.readFile ./common.py + "\n" + builtins.readFile name;
      mkTestWith = globalTimeout: name: file: pkgs.testers.runNixOSTest {
        inherit name globalTimeout;
        skipTypeCheck = true;
        skipLint = true;
        nodes.machine = node;
        testScript = script file;
      };
      mkTest = mkTestWith 3600;
      # The webui stage forwards core's ports to the host's loopback, for a
      # browser reached through an ssh tunnel.
      mkStage = name: file: pkgs.testers.runNixOSTest {
        inherit name;
        globalTimeout = 6 * 3600;
        skipTypeCheck = true;
        skipLint = true;
        nodes.machine = { ... }: {
          imports = [ companionsNode ];
          networking.firewall.allowedTCPPorts = [ 4000 4080 ];
          virtualisation.forwardPorts = [
            { from = "host"; host.address = "127.0.0.1"; host.port = 14080; guest.port = 4080; }
            { from = "host"; host.address = "127.0.0.1"; host.port = 14000; guest.port = 4000; }
          ];
        };
        testScript = script file;
      };
    in
    {
      checks.${system} = {
        offline = mkTest "client-installer-offline" ./offline.py;
        # Real Rako bridge pairing itself through the client socket; no internet.
        pairing = mkTest "client-installer-pairing" ./pairing.py;
        # Real Tasmota bridge run by hand, then taken over by an install; fake
        # devices; no internet.
        tasmota = mkTest "client-installer-tasmota" ./tasmota.py;
        # Real Shelly bridge run by hand, then taken over by an install, with
        # avahi on the host and fake mDNS devices; no internet.
        shelly = pkgs.testers.runNixOSTest {
          name = "client-installer-shelly";
          globalTimeout = 3600;
          skipTypeCheck = true;
          skipLint = true;
          nodes.machine = shellyNode;
          testScript = script ./shelly.py;
        };
        # Real Zigbee bridge run by hand, then taken over by an install on the
        # engine's default network, against a fake zigbee2mqtt; no internet.
        zigbee = pkgs.testers.runNixOSTest {
          name = "client-installer-zigbee";
          globalTimeout = 3600;
          skipTypeCheck = true;
          skipLint = true;
          nodes.machine = zigbeeNode;
          testScript = script ./zigbee.py;
        };
        # In-place updates: auto update, approval, health rollback, restarts
        # mid-update, dismiss, manual rollback; no internet.
        updates = mkTestWith (4 * 3600) "client-installer-updates" ./updates.py;
        # A client with a companion container; one check per engine.
        companions-podman = mkCompanions "podman";
        companions-docker = mkCompanions "docker";
        # The OS update flow through core, against the fake agent.
        osupdate = mkTest "client-installer-osupdate" ./osupdate.py;
        # Needs internet: run the driver outside the build sandbox
        # (nix build .#checks.x86_64-linux.live.driver; ./result/bin/nixos-test-driver).
        live = mkTest "client-installer-live" ./live.py;
        # Not a pass/fail check: a running stage for driving the webui;
        # run its driver outside the sandbox (see README).
        webui = mkStage "client-installer-webui" ./webui.py;
      };
    };
}
