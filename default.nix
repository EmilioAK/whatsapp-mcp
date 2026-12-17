{ pkgs ? import <nixpkgs> { } }:

pkgs.buildGoModule {
  pname = "whatsapp-mcp-demo";
  version = "0.6.0";

  # Allowlist build inputs. Exclude local binaries, examples and any state.
  src = pkgs.lib.fileset.toSource {
    root = ./.;
    fileset = pkgs.lib.fileset.unions [ ./go.mod ./go.sum ./cmd ./internal ./integration ];
  };
  vendorHash = "sha256-S3uitQNTqD9LJAZPl1k9FLCkUkmfQ2UBN5pySNHySAs=";
  subPackages = [ "cmd/wa-demo" "cmd/wa-sandbox" "cmd/wa-sync" "cmd/wa-monitor" "cmd/wa-voice" ];
  env.CGO_ENABLED = "0";
  ldflags = [ "-s" "-w" ];

  # A Nix build has no user bus. Run the real isolation tests on the host.
  checkPhase = ''
    runHook preCheck
    go test ./cmd/... ./internal/...
    runHook postCheck
  '';
  nativeBuildInputs = [ pkgs.makeWrapper ];
  postInstall = ''
    wrapProgram "$out/bin/wa-demo" \
      --prefix PATH : "${pkgs.lib.makeBinPath [ pkgs.bubblewrap pkgs.systemd ]}"
  '';
  meta = {
    mainProgram = "wa-demo";
    platforms = [ "x86_64-linux" ];
    description = "Private WhatsApp bridge and sandboxed Code Mode";
  };
}
