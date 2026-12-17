{ pkgs, lib, ... }:
let
  demo = import ../default.nix { inherit pkgs; };
  tunnel = import ./tunnel-client.nix { inherit pkgs; };
  socket = "/run/wa-demo.sock";
  secret = "/etc/credstore.encrypted/wa-demo-api-key";
  tunnelEnv = "/var/lib/wa-demo-credentials/tunnel.env";
  common = {
    NoNewPrivileges = true;
    CapabilityBoundingSet = "";
    PrivateTmp = true;
    PrivateDevices = true;
    ProtectSystem = "strict";
    ProtectHome = true;
    ProtectKernelTunables = true;
    ProtectKernelModules = true;
    ProtectControlGroups = true;
    ProtectKernelLogs = true;
    RestrictSUIDSGID = true;
    LockPersonality = true;
    MemoryDenyWriteExecute = true;
    SystemCallArchitectures = "native";
    UMask = "0077";
    LimitCORE = 0;
    TasksMax = 64;
    MemoryMax = "384M";
    MemorySwapMax = 0;
    Restart = "on-failure";
    RestartSec = "5s";
  };
in {
  users.groups.wa-index = { };
  users.users.wa-sync = {
    isSystemUser = true;
    group = "wa-index";
    description = "WhatsApp linked device";
  };
  # Only this service connects to WhatsApp. Its private subdirectory is
  # mode 0700. The broker gets read-only access to the WAL index.
  systemd.services.wa-sync = {
    description = "WhatsApp linked device and private pairing controls";
    wantedBy = [ "multi-user.target" ];
    wants = [ "network-online.target" ];
    after = [ "network-online.target" ];
    serviceConfig = common // {
      User = "wa-sync";
      Group = "wa-index";
      StateDirectory = [ "wa-sync" "wa-index" ];
      StateDirectoryMode = "0750";
      RuntimeDirectory = "wa-live";
      RuntimeDirectoryMode = "0750";
      UMask = "0027";
      MemoryMax = "2G";
      TasksMax = 128;
      WorkingDirectory = "/var/lib/wa-sync";
      RestrictAddressFamilies = [ "AF_UNIX" "AF_INET" "AF_INET6" "AF_NETLINK" ];
      ExecStart = "${demo}/bin/wa-sync";
    };
    environment = {
      GOMEMLIMIT = "1200MiB";
      WA_ADMIN_USER = "emilio";
      SSL_CERT_FILE = "/etc/ssl/certs/ca-certificates.crt";
    };
  };

  users.groups.wa-watch = { };
  users.groups.wa-events = { };
  users.users.wa-events = {
    isSystemUser = true;
    group = "wa-events";
    description = "WhatsApp status event delivery";
  };
  # Only the event worker holds callback credentials. It has no chat,
  # device or tunnel socket group and exposes a private socket to wa-demo.
  systemd.services.wa-events = {
    description = "WhatsApp health event subscriptions";
    wantedBy = [ "multi-user.target" ];
    after = [ "network.target" ];
    serviceConfig = common // {
      User = "wa-events";
      Group = "wa-demo";
      SupplementaryGroups = [ "wa-watch" ];
      StateDirectory = "wa-events";
      StateDirectoryMode = "0700";
      RuntimeDirectory = "wa-events";
      RuntimeDirectoryMode = "0750";
      WorkingDirectory = "/var/lib/wa-events";
      RestrictAddressFamilies = [ "AF_UNIX" "AF_INET" "AF_INET6" "AF_NETLINK" ];
      InaccessiblePaths = [ "-/var/lib/wa-index" "-/var/lib/wa-sync" "-/var/lib/wa-demo" ];
      ExecStart = "${demo}/bin/wa-monitor events";
    };
    environment.SSL_CERT_FILE = "/etc/ssl/certs/ca-certificates.crt";
  };

  # This oneshot is the sole component allowed to request unit restarts.
  # All probes are local Unix sockets. A path unit provides a fast check
  # on device state changes in addition to the one-minute timer.
  systemd.services.wa-watch = {
    description = "Check WhatsApp, database, sandbox, tunnel and event delivery";
    after = [ "wa-sync.service" "wa-demo.service" "wa-demo-tunnel.service" "wa-events.service" ];
    path = [ pkgs.systemd ];
    environment.WA_TUNNEL_VERSION = tunnel.version;
    serviceConfig = (builtins.removeAttrs common [ "Restart" "RestartSec" ]) // {
      Type = "oneshot";
      TimeoutStartSec = "35s";
      User = "root";
      Group = "wa-watch";
      RuntimeDirectory = "wa-watch";
      RuntimeDirectoryMode = "0750";
      RuntimeDirectoryPreserve = "yes";
      CapabilityBoundingSet = "CAP_DAC_OVERRIDE";
      PrivateNetwork = true;
      RestrictAddressFamilies = [ "AF_UNIX" ];
      InaccessiblePaths = [ "-/var/lib/wa-sync" "-/var/lib/wa-events" "-/var/lib/wa-demo-credentials" ];
      ExecStart = "${demo}/bin/wa-monitor check";
    };
  };
  systemd.timers.wa-watch = {
    description = "Check WhatsApp every minute";
    wantedBy = [ "timers.target" ];
    timerConfig = {
      OnBootSec = "30s";
      OnUnitActiveSec = "60s";
      AccuracySec = "1s";
    };
  };
  systemd.paths.wa-watch = {
    description = "Run a WhatsApp check on link state changes";
    wantedBy = [ "multi-user.target" ];
    pathConfig.PathChanged = "/run/wa-live/changed";
  };

  users.groups.wa-demo = { };
  users.groups.wa-tunnel = { };
  users.users.wa-demo = {
    isSystemUser = true;
    group = "wa-demo";
    description = "WhatsApp MCP broker";
    # Only this account's user manager launches the ephemeral sandboxes.
    linger = true;
    home = "/var/lib/wa-demo";
    createHome = true;
    homeMode = "0700";
  };
  users.users.wa-tunnel = {
    isSystemUser = true;
    group = "wa-tunnel";
    description = "OpenAI tunnel for the WhatsApp MCP";
  };

  systemd.sockets.wa-demo = {
    description = "Private MCP socket for wa-tunnel";
    wantedBy = [ "sockets.target" ];
    socketConfig = {
      ListenStream = socket;
      SocketMode = "0660";
      SocketUser = "root";
      SocketGroup = "wa-tunnel";
      RemoveOnStop = true;
    };
  };

  systemd.services.wa-demo = {
    description = "WhatsApp Code Mode MCP (linked account)";
    wantedBy = [ "multi-user.target" ];
    requires = [ "wa-demo.socket" ];
    wants = [ "linger-users.service" "wa-sync.service" "wa-events.service" ];
    after = [ "wa-sync.service" "wa-demo.socket" "linger-users.service" "systemd-logind.service" ];
    serviceConfig = common // {
      User = "wa-demo";
      # ProtectHome=yes also hides the user bus below /run/user. Keep it
      # read-only while hiding home directories completely.
      ProtectHome = "read-only";
      InaccessiblePaths = [ "/home" "/root" ];
      Group = "wa-demo";
      SupplementaryGroups = [ "wa-index" "wa-watch" ];
      PrivateNetwork = true;
      RestrictAddressFamilies = [ "AF_UNIX" ];
      # The user bus is needed for systemd-run --user. A failing sandbox
      # self-test stops the broker before it accepts any tool calls.
      ExecStart = pkgs.writeShellScript "wa-demo-start" ''
        set -eu
        export XDG_RUNTIME_DIR="/run/user/$(${pkgs.coreutils}/bin/id -u)"
        for i in {1..25}; do
          test ! -S "$XDG_RUNTIME_DIR/systemd/private" || break
          ${pkgs.coreutils}/bin/sleep 0.2
        done
        exec ${demo}/bin/wa-demo --systemd-socket --live
      '';
    };
  };

  # No listener on TCP, including the tunnel's local health endpoint.
  # The host-encrypted runtime key and ID stay outside the Nix store.
  systemd.services.wa-demo-tunnel = {
    description = "OpenAI Secure MCP Tunnel for WhatsApp";
    wantedBy = [ "multi-user.target" ];
    wants = [ "network-online.target" "wa-demo.service" ];
    requires = [ "wa-demo.socket" ];
    after = [ "network-online.target" "wa-demo.socket" "wa-demo.service" ];
    unitConfig.ConditionPathExists = [ tunnelEnv secret ];
    serviceConfig = common // {
      User = "wa-tunnel";
      Group = "wa-tunnel";
      RuntimeDirectory = "wa-demo-tunnel";
      RuntimeDirectoryMode = "0700";
      WorkingDirectory = "/run/wa-demo-tunnel";
      EnvironmentFile = tunnelEnv;
      LoadCredentialEncrypted = [ "wa-demo-api-key:${secret}" ];
      RestrictAddressFamilies = [ "AF_UNIX" "AF_INET" "AF_INET6" "AF_NETLINK" ];
      RestartSec = "20s";
      ExecStart = lib.concatStringsSep " " [
        "${tunnel}/bin/tunnel-client" "run"
        "--control-plane.api-key=file:%d/wa-demo-api-key"
        "--mcp.server-url=channel=main,url=http://localhost/mcp,unix-socket=${socket}"
        "--health.unix-socket=/run/wa-demo-tunnel/health.sock"
        "--control-plane.max-inflight=2"
        "--log.level=warn"
      ];
    };
    environment = {
      HOME = "/run/wa-demo-tunnel";
      LOG_FORMAT = "json";
      SSL_CERT_FILE = "/etc/ssl/certs/ca-certificates.crt";
    };
  };
}
