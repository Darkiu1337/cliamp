#!/usr/bin/env bash
set -euo pipefail

REPO_URL="${CLIAMP_REPO_URL:-https://github.com/Darkiu1337/cliamp.git}"
BRANCH="${CLIAMP_BRANCH:-main}"
INSTALL_DIR="${CLIAMP_INSTALL_DIR:-/usr/local/bin}"

info()  { printf '\033[1;34m==>\033[0m %s\n' "$*"; }
ok()    { printf '\033[1;32m✓\033[0m %s\n' "$*"; }
warn()  { printf '\033[1;33m!\033[0m %s\n' "$*"; }
error() { printf '\033[1;31m✗\033[0m %s\n' "$*" >&2; exit 1; }

find_go() {
  if command -v go >/dev/null 2>&1; then
    echo "go"
    return
  fi
  if command -v mise >/dev/null 2>&1; then
    echo "mise exec -- go"
    return
  fi
  error "Go não encontrado. Instale o Go (ex: sudo pacman -S go) ou o mise e tente novamente."
}

GO_CMD="$(find_go)"
TMP_DIR=""
cleanup() {
  if [[ -n "$TMP_DIR" && -d "$TMP_DIR" ]]; then
    rm -rf "$TMP_DIR"
  fi
}
trap cleanup EXIT

if [[ -f "./go.mod" ]] && grep -q "github.com/bjarneo/cliamp" ./go.mod 2>/dev/null; then
  SRC_DIR="$(pwd)"
  info "Usando repositório local em $SRC_DIR"
else
  command -v git >/dev/null 2>&1 || error "git não encontrado."
  TMP_DIR="$(mktemp -d)"
  info "Clonando $REPO_URL (branch $BRANCH)..."
  git clone --depth 1 --branch "$BRANCH" "$REPO_URL" "$TMP_DIR/cliamp"
  SRC_DIR="$TMP_DIR/cliamp"
fi

BUILD_BIN="$(mktemp)"
cleanup_all() {
  rm -f "$BUILD_BIN"
  cleanup
}
trap cleanup_all EXIT

info "Compilando cliamp..."
(
  cd "$SRC_DIR"
  # shellcheck disable=SC2086
  $GO_CMD build -o "$BUILD_BIN" .
)
chmod +x "$BUILD_BIN"

EXISTING_BINS="$(which -a cliamp 2>/dev/null || true)"
if [[ -n "$EXISTING_BINS" ]]; then
  info "Instalação existente detectada:"
  echo "$EXISTING_BINS" | sed 's/^/    /'
fi

install_target() {
  local target_dir="$1"
  local target_bin="$target_dir/cliamp"
  if [[ -e "$target_bin" || -L "$target_bin" ]]; then
    info "Substituindo binário existente em $target_bin..."
  else
    info "Instalando em $target_bin..."
  fi

  if [[ -w "$target_dir" ]] || { [[ ! -d "$target_dir" ]] && mkdir -p "$target_dir" 2>/dev/null; }; then
    install -m 0755 "$BUILD_BIN" "$target_bin"
  else
    command -v sudo >/dev/null 2>&1 || return 1
    sudo mkdir -p "$target_dir"
    sudo install -m 0755 "$BUILD_BIN" "$target_bin"
  fi
  return 0
}

if ! install_target "$INSTALL_DIR"; then
  FALLBACK_DIR="$HOME/.local/bin"
  warn "Sem permissão para escrever em $INSTALL_DIR; instalando em $FALLBACK_DIR."
  mkdir -p "$FALLBACK_DIR"
  install_target "$FALLBACK_DIR"
  INSTALL_DIR="$FALLBACK_DIR"
fi

# Se houver uma cópia antiga em ~/.local/bin e instalamos em /usr/local/bin, atualiza também para evitar confusão.
if [[ "$INSTALL_DIR" != "$HOME/.local/bin" && -f "$HOME/.local/bin/cliamp" && ! -L "$HOME/.local/bin/cliamp" ]]; then
  info "Atualizando cópia antiga em $HOME/.local/bin/cliamp..."
  install -m 0755 "$BUILD_BIN" "$HOME/.local/bin/cliamp"
fi

# Instala o atalho no menu de aplicativos (.desktop) e os ícones no perfil do usuário.
install_desktop_entry() {
  local apps_dir="${XDG_DATA_HOME:-$HOME/.local/share}/applications"
  local icons_dir="${XDG_DATA_HOME:-$HOME/.local/share}/icons/hicolor"
  mkdir -p "$apps_dir" "$icons_dir/512x512/apps" "$icons_dir/scalable/apps"

  if [[ -f "$SRC_DIR/Cliamp.png" ]]; then
    install -m 0644 "$SRC_DIR/Cliamp.png" "$icons_dir/512x512/apps/cliamp.png"
  fi
  if [[ -f "$SRC_DIR/Cliamp.svg" ]]; then
    install -m 0644 "$SRC_DIR/Cliamp.svg" "$icons_dir/scalable/apps/cliamp.svg"
  fi

  cat > "$apps_dir/cliamp.desktop" <<EOF
[Desktop Entry]
Name=cliamp
GenericName=Player de Música
Comment=Player de música retrô no terminal inspirado no Winamp 2.x
Exec=$INSTALL_DIR/cliamp
Icon=cliamp
Terminal=true
Type=Application
Categories=Audio;Music;Player;AudioVideo;ConsoleOnly;
Keywords=music;musica;audio;player;terminal;tui;winamp;radio;podcast;youtube;ytmusic;
StartupNotify=false
EOF
  chmod 0644 "$apps_dir/cliamp.desktop"

  if command -v update-desktop-database >/dev/null 2>&1; then
    update-desktop-database "$apps_dir" >/dev/null 2>&1 || true
  fi
  if command -v gtk-update-icon-cache >/dev/null 2>&1; then
    gtk-update-icon-cache -f -t "$icons_dir" >/dev/null 2>&1 || true
  fi
  ok "Atalho do menu de apps instalado em $apps_dir/cliamp.desktop"
}

install_desktop_entry

ACTIVE_BIN="$(command -v cliamp || true)"
ok "cliamp instalado em $INSTALL_DIR/cliamp"
if [[ -n "$ACTIVE_BIN" ]]; then
  ok "Binário ativo no PATH: $ACTIVE_BIN ($("$ACTIVE_BIN" --version 2>&1 || true))"
  if [[ "$ACTIVE_BIN" != "$INSTALL_DIR/cliamp" ]]; then
    warn "Atenção: '$ACTIVE_BIN' tem prioridade sobre '$INSTALL_DIR/cliamp' no seu PATH."
    warn "Execute diretamente '$INSTALL_DIR/cliamp' ou coloque '$INSTALL_DIR' antes no PATH."
  fi
fi
