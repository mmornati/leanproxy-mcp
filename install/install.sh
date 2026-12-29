#!/bin/sh
# Installs the leanproxy-mcp binary from a GitHub release.
#
#   curl -fsSL https://raw.githubusercontent.com/mmornati/leanproxy-mcp/main/install/install.sh | sh
#
# Environment:
#   VERSION      release to install, e.g. vX.Y.Z or X.Y.Z (default: latest)
#   INSTALL_DIR  destination directory (default: /usr/local/bin; sudo is
#                used when it is not writable)
#   VERIFY_ATTESTATION
#                auto (default): verify the build provenance when the GitHub
#                CLI (gh) is installed and logged in, otherwise say how to
#                do it by hand; require: fail when it cannot be verified;
#                skip: do not verify
#
# The release archive is verified against the release's checksums.txt
# before anything is installed. checksums.txt comes from the same release,
# so this only catches a damaged download. With gh, the archive's build
# provenance is verified too: it must have been built by this repository's
# release workflow for the requested tag (`gh attestation verify`); the
# installation stops if that check fails. Only the binary is installed: no config
# files are written and no shell completions are installed (generate them
# with `leanproxy-mcp completion bash|zsh|fish`).
set -eu

REPO_OWNER="mmornati"
REPO_NAME="leanproxy-mcp"
BINARY="leanproxy-mcp"

INSTALL_DIR="${INSTALL_DIR:-/usr/local/bin}"
VERSION="${VERSION:-latest}"
VERIFY_ATTESTATION="${VERIFY_ATTESTATION:-auto}"

# The workflow that builds and attests the releases.
SIGNER_WORKFLOW="${REPO_OWNER}/${REPO_NAME}/.github/workflows/release.yml"

info() {
    echo "==> $*"
}

fail() {
    echo "error: $*" >&2
    exit 1
}

detect_os() {
    case "$(uname -s)" in
        Linux) echo "linux" ;;
        Darwin) echo "darwin" ;;
        *) fail "unsupported operating system: $(uname -s) (supported: Linux, macOS)" ;;
    esac
}

detect_arch() {
    case "$(uname -m)" in
        x86_64 | amd64) echo "amd64" ;;
        aarch64 | arm64) echo "arm64" ;;
        *) fail "unsupported architecture: $(uname -m) (supported: amd64, arm64)" ;;
    esac
}

# fetch URL DEST: download URL to DEST (DEST "-" writes to stdout).
fetch() {
    if command -v curl >/dev/null 2>&1; then
        curl -fsSL "$1" -o "$2"
    elif command -v wget >/dev/null 2>&1; then
        wget -q "$1" -O "$2"
    else
        fail "neither curl nor wget is installed"
    fi
}

latest_tag() {
    fetch "https://api.github.com/repos/${REPO_OWNER}/${REPO_NAME}/releases/latest" - |
        sed -n 's/.*"tag_name": *"\([^"]*\)".*/\1/p' | head -n 1
}

sha256_of() {
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$1" | awk '{print $1}'
    elif command -v shasum >/dev/null 2>&1; then
        shasum -a 256 "$1" | awk '{print $1}'
    else
        fail "neither sha256sum nor shasum is installed; cannot verify the download"
    fi
}

# gh_unusable: prints why `gh attestation verify` cannot be used here;
# prints nothing when it can.
gh_unusable() {
    if ! command -v gh >/dev/null 2>&1; then
        echo "the GitHub CLI (gh) is not installed"
    elif ! gh attestation verify --help 2>/dev/null </dev/null | grep -q -e '--source-ref'; then
        echo "this version of gh is too old"
    elif ! gh auth status --hostname github.com >/dev/null 2>&1 </dev/null; then
        echo "gh is not logged in to github.com"
    fi
}

# verify_provenance FILE TAG: checks that FILE was built by the release
# workflow of this repository, for TAG. Never fails merely because gh is
# missing (unless VERIFY_ATTESTATION=require); fails when the check runs
# and does not pass.
verify_provenance() {
    case "$VERIFY_ATTESTATION" in
        auto | require) ;;
        skip)
            info "Build provenance not verified (VERIFY_ATTESTATION=skip)"
            return 0
            ;;
        *) fail "VERIFY_ATTESTATION must be auto, require or skip (got '${VERIFY_ATTESTATION}')" ;;
    esac

    reason=$(gh_unusable)
    if [ -n "$reason" ]; then
        if [ "$VERIFY_ATTESTATION" = "require" ]; then
            fail "cannot verify the build provenance: ${reason}"
        fi
        info "Build provenance not verified (${reason}). To verify by hand: gh attestation verify <archive> --repo ${REPO_OWNER}/${REPO_NAME}"
        return 0
    fi

    gh attestation verify "$1" \
        --repo "${REPO_OWNER}/${REPO_NAME}" \
        --signer-workflow "$SIGNER_WORKFLOW" \
        --source-ref "refs/tags/$2" >/dev/null </dev/null ||
        fail "build provenance check failed for $(basename "$1") (gh attestation verify, see above). Nothing was installed. Releases older than v0.11 carry no attestation: for those only, set VERIFY_ATTESTATION=skip"
    info "Build provenance verified (built by ${SIGNER_WORKFLOW} at $2)"
}

main() {
    os=$(detect_os)
    arch=$(detect_arch)

    if [ "$VERSION" = "latest" ]; then
        tag=$(latest_tag)
        [ -n "$tag" ] || fail "could not determine the latest release of ${REPO_OWNER}/${REPO_NAME}"
    else
        tag="v${VERSION#v}"
    fi
    version="${tag#v}"

    archive="${BINARY}_${version}_${os}_${arch}.tar.gz"
    base_url="https://github.com/${REPO_OWNER}/${REPO_NAME}/releases/download/${tag}"

    tmp_dir=$(mktemp -d)
    trap 'rm -rf "$tmp_dir"' EXIT
    trap 'exit 1' INT TERM

    info "Downloading ${archive} (${tag})"
    fetch "${base_url}/${archive}" "${tmp_dir}/${archive}" ||
        fail "could not download ${base_url}/${archive}"
    fetch "${base_url}/checksums.txt" "${tmp_dir}/checksums.txt" ||
        fail "could not download ${base_url}/checksums.txt"

    # Match the file name exactly: checksums.txt also lists
    # "<archive>.sbom.json", which a substring match would pick up too.
    expected=$(awk -v f="$archive" '$2 == f {print $1}' "${tmp_dir}/checksums.txt")
    [ -n "$expected" ] || fail "${archive} is not listed in checksums.txt"
    actual=$(sha256_of "${tmp_dir}/${archive}")
    [ "$actual" = "$expected" ] ||
        fail "checksum mismatch for ${archive} (expected ${expected}, got ${actual})"
    info "Checksum verified"

    verify_provenance "${tmp_dir}/${archive}" "$tag"

    tar -xzf "${tmp_dir}/${archive}" -C "$tmp_dir" "$BINARY" ||
        fail "${archive} does not contain ${BINARY}"

    sudo=""
    if [ ! -d "$INSTALL_DIR" ]; then
        mkdir -p "$INSTALL_DIR" 2>/dev/null || sudo="sudo"
    elif [ ! -w "$INSTALL_DIR" ]; then
        sudo="sudo"
    fi
    if [ -n "$sudo" ]; then
        command -v sudo >/dev/null 2>&1 ||
            fail "${INSTALL_DIR} is not writable and sudo is unavailable; set INSTALL_DIR to a writable directory"
        info "${INSTALL_DIR} is not writable; using sudo"
        sudo mkdir -p "$INSTALL_DIR"
    fi
    $sudo install -m 0755 "${tmp_dir}/${BINARY}" "${INSTALL_DIR}/${BINARY}"

    info "Installed ${BINARY} ${tag} to ${INSTALL_DIR}/${BINARY}"
    case ":${PATH}:" in
        *":${INSTALL_DIR}:"*) ;;
        *) info "Note: ${INSTALL_DIR} is not on your PATH" ;;
    esac
    info "Shell completions: run '${BINARY} completion --help'"
}

main "$@"
