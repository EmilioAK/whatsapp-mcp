{ pkgs }:
pkgs.stdenvNoCC.mkDerivation rec {
  pname = "openai-tunnel-client";
  version = "0.0.23";
  src = pkgs.fetchurl {
    url = "https://github.com/openai/tunnel-client/releases/download/v${version}/tunnel-client-v${version}-linux-amd64.zip";
    hash = "sha256-7+yUFcSlZfVp2Ty1NXgkKL9T0OyVZq+7gKNS6FJcGS8=";
  };
  nativeBuildInputs = [ pkgs.unzip ];
  dontUnpack = true;
  dontStrip = true;
  dontPatchELF = true;
  installPhase = ''
    mkdir -p "$out/bin" "$out/share/licenses/tunnel-client"
    unzip -p "$src" tunnel-client > "$out/bin/tunnel-client"
    chmod 0555 "$out/bin/tunnel-client"
    unzip -j "$src" LICENSE NOTICE '*-licenses.txt' -d "$out/share/licenses/tunnel-client"
  '';
  doInstallCheck = true;
  installCheckPhase = ''
    "$out/bin/tunnel-client" --version | grep -F "${version}+"
  '';
  meta = {
    mainProgram = "tunnel-client";
    platforms = [ "x86_64-linux" ];
    description = "OpenAI Secure MCP Tunnel client";
  };
}
