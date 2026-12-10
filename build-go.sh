#!/usr/bin/env bash
# AI-Tool Go 插件化版本跨平台零 CGO 一键静态发布脚本（Linux / macOS / CI）。
# 双形态交付：
#   - Windows (windows/amd64, 可选 windows/arm64): 默认产出单文件原生桌面 GUI 程序 AI-Tool.exe
#     （自动内嵌前端 + -H=windowsgui 无黑框 + 系统托盘最小化常驻，亦支持 --headless）。
#   - Linux (linux/amd64, linux/arm64): 保持无头 Web 服务端 aitool-server，部署后浏览器访问。
#
# 示例：
#   ./build-go.sh
#   ./build-go.sh --embed-frontend
#   ./build-go.sh --embed-frontend --minimal --wasm --include-windows-arm64

set -euo pipefail

VERSION=""
OUTPUT_DIR="dist"
EMBED_FRONTEND=0
INCLUDE_WASM=0
BUILD_MINIMAL=0
INCLUDE_WIN_ARM64=0
BUILD_HEADLESS_WINDOWS=0
SKIP_FRONTEND=0
GO_BIN="${GO_BIN:-go}"

usage() {
  cat <<'EOF'
Usage: ./build-go.sh [options]
  --version <ver>           指定版本号（默认读取 go/internal/config/version.go）
  --output <dir>            输出目录（默认 dist）
  --embed-frontend          对 Linux 目标也启用 go:embed 单二进制内嵌前端（Windows 桌面端默认自动内嵌）
  --minimal                 额外构建极简网关版（minimal_gateway）
  --wasm                    启用纯 Go wazero Wasm 沙箱（wasm_plugins）
  --include-windows-arm64   额外构建 windows/arm64 (AI-Tool.exe)
  --headless-windows        额外构建 Windows 命令行无头版 aitool-server.exe
  --skip-frontend           跳过前端 npm run build（复用已有 go/wwwroot）
  -h, --help                显示帮助
EOF
}

while [[ $# -gt 0 ]]; do
  case "$1" in
    --version)
      VERSION="${2:?missing value for --version}"
      shift 2
      ;;
    --output)
      OUTPUT_DIR="${2:?missing value for --output}"
      shift 2
      ;;
    --embed-frontend)
      EMBED_FRONTEND=1
      shift
      ;;
    --minimal)
      BUILD_MINIMAL=1
      shift
      ;;
    --wasm)
      INCLUDE_WASM=1
      shift
      ;;
    --include-windows-arm64)
      INCLUDE_WIN_ARM64=1
      shift
      ;;
    --headless-windows)
      BUILD_HEADLESS_WINDOWS=1
      shift
      ;;
    --skip-frontend)
      SKIP_FRONTEND=1
      shift
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "未知参数: $1" >&2
      usage >&2
      exit 1
      ;;
  esac
done

REPO_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
GO_DIR="${REPO_ROOT}/go"
FRONTEND_DIR="${REPO_ROOT}/frontend"
EMBED_TARGET_DIR="${GO_DIR}/internal/web/embedded_wwwroot"

if [[ "${OUTPUT_DIR}" = /* ]]; then
  DIST_ROOT="${OUTPUT_DIR}"
else
  DIST_ROOT="${REPO_ROOT}/${OUTPUT_DIR}"
fi

if [[ -z "${VERSION}" ]]; then
  VER_FILE="${GO_DIR}/internal/config/version.go"
  if [[ -f "${VER_FILE}" ]]; then
    VERSION="$(sed -n 's/.*Version[[:space:]]*=[[:space:]]*"\([^"]*\)".*/\1/p' "${VER_FILE}" | head -n 1)"
  fi
  VERSION="${VERSION:-2.0.0}"
fi

BUILD_TIME="$(date -u +%Y-%m-%dT%H:%M:%SZ)"
LD_FLAGS="-s -w -X github.com/kaixin1995/AITool/go/internal/config.Version=${VERSION} -X github.com/kaixin1995/AITool/go/internal/config.BuildTime=${BUILD_TIME}"
WIN_GUI_LD_FLAGS="-H=windowsgui ${LD_FLAGS}"

clean_embed_dir() {
  if [[ -d "${EMBED_TARGET_DIR}" ]]; then
    find "${EMBED_TARGET_DIR}" -mindepth 1 -maxdepth 1 ! -name '.gitkeep' -exec rm -rf {} +
  fi
}

trap clean_embed_dir EXIT
mkdir -p "${DIST_ROOT}"
clean_embed_dir

sync_frontend_dist() {
  if [[ "${SKIP_FRONTEND}" -eq 0 ]]; then
    if [[ ! -d "${FRONTEND_DIR}" ]]; then
      echo "未找到 frontend 目录: ${FRONTEND_DIR}" >&2
      exit 1
    fi
    (
      cd "${FRONTEND_DIR}"
      if [[ ! -d "node_modules" ]]; then
        echo "[frontend] 安装 npm 依赖..."
        npm ci
      fi
      echo "[frontend] 构建前端静态产物..."
      npm run build
    )
  fi

  if [[ -f "${GO_DIR}/wwwroot/index.html" ]]; then
    echo "${GO_DIR}/wwwroot"
    return
  fi
  if [[ -f "${FRONTEND_DIR}/dist/index.html" ]]; then
    echo "${FRONTEND_DIR}/dist"
    return
  fi
  echo "未找到前端构建产物 ${GO_DIR}/wwwroot/index.html 或 ${FRONTEND_DIR}/dist/index.html" >&2
  exit 1
}

FRONTEND_DIST=""
if [[ "${EMBED_FRONTEND}" -eq 1 || -f "${FRONTEND_DIR}/package.json" ]]; then
  FRONTEND_DIST="$(sync_frontend_dist)"
fi

if [[ -n "${FRONTEND_DIST}" ]]; then
  cp -R "${FRONTEND_DIST}/." "${EMBED_TARGET_DIR}/"
elif [[ "${EMBED_FRONTEND}" -eq 1 ]]; then
  echo "启用了 --embed-frontend 但找不到有效前端产物" >&2
  exit 1
fi

sha256_file() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  else
    shasum -a 256 "$1" | awk '{print $1}'
  fi
}

TARGETS=("windows/amd64/.exe" "linux/amd64/" "linux/arm64/")
if [[ "${INCLUDE_WIN_ARM64}" -eq 1 ]]; then
  TARGETS+=("windows/arm64/.exe")
fi

CHECKSUM_FILE="${DIST_ROOT}/SHA256SUMS.txt"
: > "${CHECKSUM_FILE}"

(
  cd "${GO_DIR}"
  for entry in "${TARGETS[@]}"; do
    IFS='/' read -r goos goarch ext <<< "${entry}"
    plat_dir="${DIST_ROOT}/${goos}-${goarch}"
    mkdir -p "${plat_dir}"

    if [[ "${goos}" == "windows" ]]; then
      rm -rf "${plat_dir}/start-windows.bat" "${plat_dir}/wwwroot" "${plat_dir}/aitool-server-minimal.exe"
      if [[ "${BUILD_HEADLESS_WINDOWS}" -eq 0 ]]; then
        rm -f "${plat_dir}/aitool-server.exe"
      fi

      win_tags=()
      [[ -n "${FRONTEND_DIST}" ]] && win_tags+=("embed_frontend")
      [[ "${INCLUDE_WASM}" -eq 1 ]] && win_tags+=("wasm_plugins")
      win_tag_arg="$(IFS=,; echo "${win_tags[*]}")"

      gui_out="${plat_dir}/AI-Tool.exe"
      echo "[go build] windows desktop GUI (${win_tag_arg:-default}) -> ${goos}/${goarch} (AI-Tool.exe)"
      if [[ -n "${win_tag_arg}" ]]; then
        CGO_ENABLED=0 GOOS="${goos}" GOARCH="${goarch}" "${GO_BIN}" build -trimpath -tags "${win_tag_arg}" -ldflags "${WIN_GUI_LD_FLAGS}" -o "${gui_out}" ./cmd/aitool-server
      else
        CGO_ENABLED=0 GOOS="${goos}" GOARCH="${goarch}" "${GO_BIN}" build -trimpath -ldflags "${WIN_GUI_LD_FLAGS}" -o "${gui_out}" ./cmd/aitool-server
      fi

      if [[ "${BUILD_MINIMAL}" -eq 1 ]]; then
        min_win_tags=("minimal_gateway")
        [[ -n "${FRONTEND_DIST}" ]] && min_win_tags+=("embed_frontend")
        min_win_tag_arg="$(IFS=,; echo "${min_win_tags[*]}")"
        min_gui_out="${plat_dir}/AI-Tool-minimal.exe"
        echo "[go build] windows desktop minimal (${min_win_tag_arg}) -> ${goos}/${goarch}"
        CGO_ENABLED=0 GOOS="${goos}" GOARCH="${goarch}" "${GO_BIN}" build -trimpath -tags "${min_win_tag_arg}" -ldflags "${WIN_GUI_LD_FLAGS}" -o "${min_gui_out}" ./cmd/aitool-server
      fi

      if [[ "${BUILD_HEADLESS_WINDOWS}" -eq 1 ]]; then
        hl_tags=("headless_server")
        [[ -n "${FRONTEND_DIST}" ]] && hl_tags+=("embed_frontend")
        [[ "${INCLUDE_WASM}" -eq 1 ]] && hl_tags+=("wasm_plugins")
        hl_tag_arg="$(IFS=,; echo "${hl_tags[*]}")"
        hl_out="${plat_dir}/aitool-server.exe"
        echo "[go build] windows headless CLI (${hl_tag_arg}) -> ${goos}/${goarch}"
        CGO_ENABLED=0 GOOS="${goos}" GOARCH="${goarch}" "${GO_BIN}" build -trimpath -tags "${hl_tag_arg}" -ldflags "${LD_FLAGS}" -o "${hl_out}" ./cmd/aitool-server
      fi
    else
      tags=()
      [[ "${EMBED_FRONTEND}" -eq 1 ]] && tags+=("embed_frontend")
      [[ "${INCLUDE_WASM}" -eq 1 ]] && tags+=("wasm_plugins")
      tag_arg="$(IFS=,; echo "${tags[*]}")"

      srv_out="${plat_dir}/aitool-server${ext}"
      echo "[go build] linux web server (${tag_arg:-default}) -> ${goos}/${goarch}"
      if [[ -n "${tag_arg}" ]]; then
        CGO_ENABLED=0 GOOS="${goos}" GOARCH="${goarch}" "${GO_BIN}" build -trimpath -tags "${tag_arg}" -ldflags "${LD_FLAGS}" -o "${srv_out}" ./cmd/aitool-server
      else
        CGO_ENABLED=0 GOOS="${goos}" GOARCH="${goarch}" "${GO_BIN}" build -trimpath -ldflags "${LD_FLAGS}" -o "${srv_out}" ./cmd/aitool-server
      fi

      if [[ "${BUILD_MINIMAL}" -eq 1 ]]; then
        min_tags=("minimal_gateway")
        [[ "${EMBED_FRONTEND}" -eq 1 ]] && min_tags+=("embed_frontend")
        min_tag_arg="$(IFS=,; echo "${min_tags[*]}")"
        min_out="${plat_dir}/aitool-server-minimal${ext}"
        echo "[go build] minimal (${min_tag_arg}) -> ${goos}/${goarch}"
        CGO_ENABLED=0 GOOS="${goos}" GOARCH="${goarch}" "${GO_BIN}" build -trimpath -tags "${min_tag_arg}" -ldflags "${LD_FLAGS}" -o "${min_out}" ./cmd/aitool-server
      fi

      if [[ -n "${FRONTEND_DIST}" && "${EMBED_FRONTEND}" -eq 0 ]]; then
        rm -rf "${plat_dir}/wwwroot"
        mkdir -p "${plat_dir}/wwwroot"
        cp -R "${FRONTEND_DIST}/." "${plat_dir}/wwwroot/"
      fi
      cp -f "${REPO_ROOT}/deploy/aitool-go.service.example" "${plat_dir}/aitool-go.service.example"
    fi

    mig_out="${plat_dir}/aitool-migrate${ext}"
    CGO_ENABLED=0 GOOS="${goos}" GOARCH="${goarch}" "${GO_BIN}" build -trimpath -ldflags "${LD_FLAGS}" -o "${mig_out}" ./cmd/aitool-migrate

    if [[ -d "${GO_DIR}/external-plugins-examples" ]]; then
      rm -rf "${plat_dir}/external-plugins-examples"
      cp -R "${GO_DIR}/external-plugins-examples" "${plat_dir}/external-plugins-examples"
    fi

    shopt -s nullglob
    for bin_file in "${plat_dir}"/AI-Tool*.exe "${plat_dir}"/aitool-*; do
      [[ -f "${bin_file}" ]] || continue
      base_name="$(basename "${bin_file}")"
      [[ "${base_name}" == *.example || "${base_name}" == *.bat ]] && continue
      hash_val="$(sha256_file "${bin_file}")"
      rel_path="${goos}-${goarch}/${base_name}"
      printf "  -> %-38s  sha256:%s\n" "${rel_path}" "${hash_val:0:12}"
      echo "${hash_val}  ${rel_path}" >> "${CHECKSUM_FILE}"
    done
    shopt -u nullglob
  done
)

echo "✓ 全平台零 CGO 静态发布构建完成 -> ${DIST_ROOT}"
