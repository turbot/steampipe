#!/usr/bin/env bash
#
# build-embedded-pg.sh - build the embedded PostgreSQL binaries from source
# and pack the relocatable .txz archive Steampipe expects.
#
# Follows design/embedded_postgres_build_instructions.md (macOS §3.2-3.4,
# Linux §3.5-3.6) and adds what that recipe lacks: pruning to the five shipped
# binaries, bundling OpenSSL (and ICU for PG16+) with relocatable library
# paths, and an ad-hoc re-sign on macOS. On macOS it builds OpenSSL and ICU
# from source (Homebrew's dylibs carry the build host's minimum macOS version)
# instead of using Homebrew's. It downloads the PostgreSQL source from
# ftp.postgresql.org and, on macOS, OpenSSL and ICU from github.com, and
# checks each against a SHA-256 pinned in this script. To build a different
# PostgreSQL version, pass it as PG_VERSION and add its line, with its
# SHA-256, to the PG_SHA256 table below.
#
# Required tools: macOS - Xcode command line tools. Linux - build-essential,
# flex, bison, curl, pkg-config, perl (shasum), libreadline-dev, zlib1g-dev,
# libssl-dev, patchelf, file (and libicu-dev for PG16+). Run it on the
# platform it builds for.
#
# Usage:
#   scripts/build-embedded-pg.sh [PG_VERSION] [OUTPUT_DIR]
#
#   PG_VERSION   PostgreSQL source version with a pinned SHA-256: 14.24
#                (default) or 18.0
#   OUTPUT_DIR   where to place the built tree + .txz (default: ./pg-build)
#
# Output: $OUTPUT_DIR/<prefix>/{bin,lib,share} and the packed archive named
# per Steampipe's pkg/db/platform/paths_*.go TarFileName:
#   darwin arm64  -> postgres-darwin-arm_64.txz
#   darwin x86_64 -> postgres-darwin-x86_64.txz
#   linux  arm64  -> postgres-linux-arm_64.txz
#   linux  x86_64 -> postgres-linux-x86_64.txz
#
set -euo pipefail

PG_VERSION="${1:-14.24}"
# The SHA-256 of each PostgreSQL source tarball this script builds, pinned
# like OPENSSL_SHA256 and ICU_SHA256 below. A new version's line takes the
# value postgresql.org publishes in postgresql-<version>.tar.bz2.sha256,
# confirmed against a second source such as Homebrew's formula for it.
case "$PG_VERSION" in
  14.24) PG_SHA256="a7fa7ed3d558172355f51406097a7bd4f6b473be80f311ef7cda96bf383d8897" ;;
  18.0)  PG_SHA256="0d5b903b1e5fe361bca7aa9507519933773eb34266b1357c4e7780fdee6d6078" ;;
  *) echo "ERROR: no pinned SHA-256 for PostgreSQL $PG_VERSION; add its line to the PG_SHA256 table in $0" >&2; exit 1 ;;
esac
OUTPUT_DIR="${2:-$(pwd)/pg-build}"
# absolute, because the script cd's into the source tree before packing
mkdir -p "$OUTPUT_DIR"
OUTPUT_DIR="$(cd "$OUTPUT_DIR" && pwd)"

OS="$(uname -s)"
ARCH="$(uname -m)"

# Map to Steampipe's expected TarFileName (pkg/db/platform/paths_*.go).
case "$OS/$ARCH" in
  Darwin/arm64)  TARFILE="postgres-darwin-arm_64.txz" ;;
  Darwin/x86_64) TARFILE="postgres-darwin-x86_64.txz" ;;
  Linux/aarch64) TARFILE="postgres-linux-arm_64.txz" ;;
  Linux/arm64)   TARFILE="postgres-linux-arm_64.txz" ;;
  Linux/x86_64)  TARFILE="postgres-linux-x86_64.txz" ;;
  *) echo "ERROR: unsupported platform $OS/$ARCH" >&2; exit 1 ;;
esac

PREFIX="$OUTPUT_DIR/postgres-${PG_VERSION}-$(echo "$OS" | tr '[:upper:]' '[:lower:]')-${ARCH}"
SRC_TARBALL="postgresql-${PG_VERSION}.tar.bz2"
SRC_URL="https://ftp.postgresql.org/pub/source/v${PG_VERSION}/${SRC_TARBALL}"
SRC_DIR="$OUTPUT_DIR/postgresql-${PG_VERSION}"

echo "== build-embedded-pg =="
echo "  PG_VERSION : $PG_VERSION"
echo "  platform   : $OS/$ARCH  -> $TARFILE"
echo "  prefix     : $PREFIX"
echo "  output dir : $OUTPUT_DIR"

cd "$OUTPUT_DIR"

# fetch_verified URL FILE SHA256 - download FILE unless present, then check its SHA-256.
fetch_verified() {
  local url="$1" file="$2" sha="$3"
  if [[ ! -f "$file" ]]; then
    echo "== downloading $url"
    curl -fL --retry 3 -o "$file.part" "$url"
    mv "$file.part" "$file"
  fi
  if [[ "$(shasum -a 256 "$file" | awk '{print $1}')" != "$sha" ]]; then
    echo "ERROR: SHA-256 mismatch for $file (expected $sha); delete it and retry" >&2
    exit 1
  fi
}

# --- fetch + extract source (postgresql.org/ftp/source) ---
# The tarball is checked against the SHA-256 pinned above, not the one
# postgresql.org publishes next to it, which comes from the same host. The
# published one must still match the pin, so a re-issued tarball or a wrong
# pin stops the build.
SRC_PUBLISHED_SHA="$(curl -fsSL --retry 3 "$SRC_URL.sha256" | awk '{print $1}')"
if [[ "$SRC_PUBLISHED_SHA" != "$PG_SHA256" ]]; then
  echo "ERROR: the SHA-256 published at $SRC_URL.sha256 ('$SRC_PUBLISHED_SHA') differs from the one pinned for PostgreSQL $PG_VERSION ($PG_SHA256)" >&2
  exit 1
fi
fetch_verified "$SRC_URL" "$SRC_TARBALL" "$PG_SHA256"
rm -rf "$SRC_DIR"
tar -xf "$SRC_TARBALL"
cd "$SRC_DIR"

# Clean the install prefix between runs. Without this, stale files from
# a prior build (e.g. an ICU bundle from a different ICU major) survive
# into the new artifact because `make install` and the wrapper's
# bundling step only write, never delete. Mirrors how SRC_DIR is
# cleaned above. Idempotent for first runs (rm -rf on a missing dir is
# a no-op).
rm -rf "$PREFIX"
mkdir -p "$PREFIX"

if [[ "$OS" == "Darwin" ]]; then
  # ---- macOS: design doc §3.2 ----
  export MACOSX_DEPLOYMENT_TARGET=11.0
  export CFLAGS="-mmacosx-version-min=11.0"
  export LDFLAGS="-mmacosx-version-min=11.0 -Wl,-rpath,@loader_path/../lib/postgresql"

  # OpenSSL is built from source, not taken from Homebrew: Homebrew's dylibs
  # carry the build host's minimum macOS version (26.0 on a current Mac), so
  # the package would not load on older systems. This is the 3.5 LTS release
  # (soname 3, like the libssl.3 / libcrypto.3 the shipped packages carry);
  # the checksum is pinned here.
  OPENSSL_VERSION="3.5.9"
  OPENSSL_SHA256="603f5602e2eef00d77fbd429d34dcd5822bb301757a1bc9cdb24c670f1eb859a"
  OPENSSL_TARBALL="openssl-${OPENSSL_VERSION}.tar.gz"
  OPENSSL_PREFIX="$OUTPUT_DIR/openssl-${OPENSSL_VERSION}-darwin-${ARCH}"
  case "$ARCH" in
    arm64)  OPENSSL_TARGET="darwin64-arm64-cc" ;;
    x86_64) OPENSSL_TARGET="darwin64-x86_64-cc" ;;
  esac
  # --openssldir only sets OpenSSL's default config and CA locations; Steampipe
  # sets OPENSSL_CONF and generates its own server certificates.
  (
    unset CFLAGS LDFLAGS
    cd "$OUTPUT_DIR"
    fetch_verified "https://github.com/openssl/openssl/releases/download/openssl-${OPENSSL_VERSION}/${OPENSSL_TARBALL}" \
      "$OPENSSL_TARBALL" "$OPENSSL_SHA256"
    rm -rf "openssl-${OPENSSL_VERSION}" "$OPENSSL_PREFIX"
    tar -xf "$OPENSSL_TARBALL"
    cd "openssl-${OPENSSL_VERSION}"
    ./Configure "$OPENSSL_TARGET" shared no-tests \
      --prefix="$OPENSSL_PREFIX" --openssldir=/etc/ssl --libdir=lib \
      -mmacosx-version-min=11.0
    make -j"$(sysctl -n hw.ncpu)"
    make install_sw
  )

  # PostgreSQL 16+ builds with ICU by default and `configure` hard-fails
  # without icu-uc/icu-i18n (PG18 in particular). PG14/15 build fine
  # without it (no ICU flag is passed).
  #
  # ICU is built from source for the same reason as OpenSSL: Homebrew's
  # dylibs carry the build host's minimum macOS version (26.0 on a current
  # Mac), so the package would fail to load on the oldest macOS Steampipe
  # supports. The ICU major is a collation-stability contract - bumping it
  # can change text sort order - so the release is pinned by checksum here.
  PG_MAJOR="${PG_VERSION%%.*}"
  ICU_CONFIGURE=()
  if [[ "$PG_MAJOR" -ge 16 ]]; then
    ICU_VERSION="79.1"
    ICU_SHA256="06fa63ecb521048f8082f12ad988f6b678d90cbd88aafce24cbc94902b191d99"
    ICU_TARBALL="icu4c-${ICU_VERSION}-sources.tgz"
    ICU_PREFIX="$OUTPUT_DIR/icu-${ICU_VERSION}-darwin-${ARCH}"
    # The latter-day ICU tarballs unpack to a version-independent `icu/`
    # directory, so the extraction is keyed off the pinned tarball name
    # instead.
    (
      cd "$OUTPUT_DIR"
      fetch_verified "https://github.com/unicode-org/icu/releases/download/release-${ICU_VERSION/-/.}/${ICU_TARBALL}" \
        "$ICU_TARBALL" "$ICU_SHA256"
      rm -rf icu "$ICU_PREFIX"
      tar -xf "$ICU_TARBALL"
      cd icu/source
      # Shared libraries, matching what Homebrew's icu4c provided before and
      # what the bundling step below relocates; --with-library-bits=64 keeps
      # the build at the single architecture the packages ship.
      # --disable-tests/--disable-samples leave only icu-uc and icu-i18n,
      # which is all PostgreSQL links.
      ./configure --prefix="$ICU_PREFIX" --libdir="$ICU_PREFIX/lib" \
        --enable-shared --disable-static \
        --disable-tests --disable-samples \
        --with-library-bits=64
      make -j"$(sysctl -n hw.ncpu)"
      make install
      # ICU installs one real file per library under the full-version name
      # (libicuuc.79.1.dylib), symlinks the major-soname and unversioned
      # entries to it, and records the install name as the bare major soname
      # ("libicuuc.79.dylib"). A linker resolving `-licuuc` reads that install
      # name, so anything built against this prefix stores a relative name
      # dyld can only resolve from the current directory. Homebrew's icu4c
      # ships the same layout but with an `@rpath/libicu*.79.dylib` install
      # name, which preserves relocatability and matches what the bundling
      # step below copies. Set the soname form on the real file - symlinks
      # stay symlinks, so the copies cannot diverge.
      for stem in libicudata libicuuc libicui18n; do
        major="$stem.${ICU_VERSION%%.*}.dylib"
        for f in "$ICU_PREFIX/lib/${stem}".*.*.dylib; do
          [[ -f "$f" && ! -L "$f" ]] || continue
          install_name_tool -id "@rpath/$major" "$f"
          for dep in libicudata libicuuc; do
            install_name_tool -change "${dep}.${ICU_VERSION%%.*}.dylib" \
              "@loader_path/${dep}.${ICU_VERSION%%.*}.dylib" "$f" 2>/dev/null || true
          done
        done
      done
    )
    echo "== PG$PG_MAJOR: building --with-icu using $ICU_PREFIX"
    # `configure --with-icu` resolves ICU through pkg-config (PG18 hard-fails
    # otherwise), so point it at the freshly built .pc files instead of the
    # --with-includes/--with-libraries pair, which only covers OpenSSL here.
    export PKG_CONFIG_PATH="$ICU_PREFIX/lib/pkgconfig:${PKG_CONFIG_PATH:-}"
    ICU_CONFIGURE=(--with-icu)
  fi

  ./configure --prefix="$PREFIX" \
    --libdir="$PREFIX/lib/postgresql" \
    --datadir="$PREFIX/share/postgresql" \
    --with-openssl \
    --with-includes="$OPENSSL_PREFIX/include" \
    --with-libraries="$OPENSSL_PREFIX/lib" \
    ${ICU_CONFIGURE[@]+"${ICU_CONFIGURE[@]}"}

  make -j"$(sysctl -n hw.ncpu)"
  make install
  make -C contrib
  make -C contrib install

  # §3.2 step 11: remove the include directory.
  rm -rf "$PREFIX/include"
  # §3.2 step 12: keep only the binaries the shipped artifact ships. The
  # committed doc said "remove unneeded binaries" without enumerating them;
  # the current shipped darwin-arm64 .txz contains exactly these five.
  # Pruning to match keeps the from-source artifact structurally faithful
  # to what Steampipe ships and uses (initdb / postgres / pg_ctl for the
  # service; pg_dump / pg_restore for the migration path).
  ( cd "$PREFIX/bin"
    for b in *; do
      case "$b" in
        initdb|pg_ctl|pg_dump|pg_restore|postgres) ;;
        *) rm -f "$b" ;;
      esac
    done
  )

  # ---- macOS rpath fix: design doc §3.3 (fix_rpath.sh, inlined) ----
  (
    cd "$PREFIX"
    LIB_SUBDIR="lib/postgresql"
    BUNDLE_ROOT="$(pwd)"
    LIBPQ_PATH="$BUNDLE_ROOT/$LIB_SUBDIR/libpq.5.dylib"
    echo "🔧 Fixing libpq install name..."
    install_name_tool -id "@rpath/libpq.5.dylib" "$LIBPQ_PATH"
    # contrib modules that link libpq (dblink, postgres_fdw) reference it at
    # the build-host absolute path too.
    for so in "$BUNDLE_ROOT/$LIB_SUBDIR"/*.so; do
      [[ -f "$so" ]] || continue
      install_name_tool -change "$LIBPQ_PATH" "@loader_path/libpq.5.dylib" "$so"
    done
    echo "🔍 Processing binaries in bin/..."
    for binfile in "$BUNDLE_ROOT"/bin/*; do
      [[ -x "$binfile" && ! -d "$binfile" ]] || continue
      # the shipped artifact carries BOTH rpaths (../lib and
      # ../lib/postgresql) - match it for faithful relocatability parity.
      install_name_tool -add_rpath "@loader_path/../lib" "$binfile" 2>/dev/null || true
      install_name_tool -add_rpath "@loader_path/../$LIB_SUBDIR" "$binfile" 2>/dev/null || true
      install_name_tool -change "$BUNDLE_ROOT/$LIB_SUBDIR/libpq.5.dylib" "@rpath/libpq.5.dylib" "$binfile" 2>/dev/null || true
    done
  )

  # ---- macOS ICU bundling (PG16+; the full, unfiltered ICU) ----
  # PG18 is built --with-icu, so postgres links libicui18n/libicuuc/
  # libicudata at the build machine's absolute icu4c path - not
  # relocatable. Bundle the three ICU dylibs into lib/postgresql and
  # rewrite references (same pattern as libpq, extended to the 3-lib
  # chain): binary->icu = @rpath (bins already have the ../lib/postgresql
  # rpath); icu->icu = @loader_path (co-located in the same dir); each
  # bundled lib id = @rpath. The ICU major is pinned to whatever
  # $ICU_PREFIX provides at build time and is a collation-stability
  # contract: changing it can alter text sort order, so treat an ICU
  # major bump as a deliberate, separately-tested change.
  if [[ "$PG_MAJOR" -ge 16 ]]; then
    (
      cd "$PREFIX"
      LIB_SUBDIR="lib/postgresql"
      BUNDLE_ROOT="$(pwd)"
      echo "📦 Bundling ICU from $ICU_PREFIX"
      for stem in libicudata libicuuc libicui18n; do
        # `|| true`: under `set -o pipefail` a no-match from grep makes the
        # whole substitution exit non-zero; on a bare assignment `set -e`
        # would then abort here BEFORE the fallback/error below could run.
        src="$(ls "$ICU_PREFIX"/lib/${stem}.*.dylib 2>/dev/null | grep -E "/${stem}\.[0-9]+\.dylib$" | head -1)" || true
        [[ -z "$src" ]] && src="$(ls "$ICU_PREFIX"/lib/${stem}.*.dylib 2>/dev/null | head -1)" || true
        [[ -z "$src" ]] && { echo "ERROR: ICU lib $stem not found in $ICU_PREFIX/lib" >&2; exit 1; }
        cp -L "$src" "$BUNDLE_ROOT/$LIB_SUBDIR/$(basename "$src")"
        install_name_tool -id "@rpath/$(basename "$src")" "$BUNDLE_ROOT/$LIB_SUBDIR/$(basename "$src")"
      done
      # rewrite every reference to the ICU libraries: within a bundled ICU
      # lib -> @loader_path (siblings); elsewhere (the bin/* binaries) ->
      # @rpath. References carry the @rpath form because the from-source
      # libraries above were given that install name; the prefix and
      # Homebrew-keg patterns are kept for a prefix that still points at
      # Homebrew's icu4c.
      relocate_icu() {
        local f="$1" anchor="$2"
        otool -L "$f" | awk 'NR>1{print $1}' | while read -r dep; do
          case "$dep" in
            "$ICU_PREFIX"/*|*/icu4c*/lib/libicu*|@rpath/libicu*)
              install_name_tool -change "$dep" "$anchor/$(basename "$dep")" "$f" 2>/dev/null || true ;;
          esac
        done
      }
      for stem in libicudata libicuuc libicui18n; do
        for l in "$BUNDLE_ROOT/$LIB_SUBDIR/${stem}".*.dylib; do
          [[ -f "$l" ]] && relocate_icu "$l" "@loader_path"
        done
      done
      for binfile in "$BUNDLE_ROOT"/bin/*; do
        [[ -x "$binfile" && ! -d "$binfile" ]] || continue
        relocate_icu "$binfile" "@rpath"
      done
      echo "✅ ICU bundled: $(ls "$BUNDLE_ROOT/$LIB_SUBDIR"/libicu*.dylib | xargs -n1 basename | tr '\n' ' ')"
    )
  fi

  # ---- macOS OpenSSL bundling (PG built --with-openssl) ----
  # postgres / pg_dump / libpq / contrib (sslinfo, pgcrypto) link
  # libssl.3 + libcrypto.3 at the build machine's absolute OpenSSL install
  # path - not relocatable (dyld "Library not loaded" on any host without
  # that path).
  # Same bundle pattern as ICU: copy the two dylibs into lib/postgresql,
  # set each id -> @rpath; rewrite every reference into the OpenSSL install
  # prefix to @loader_path inside the co-located libs (libssl->libcrypto)
  # and to @rpath in the bin/* binaries. The openssl ABI soname (3) is a
  # pinned compatibility contract, like the ICU major.
  (
    cd "$PREFIX"
    LIB_SUBDIR="lib/postgresql"
    BUNDLE_ROOT="$(pwd)"
    echo "📦 Bundling OpenSSL from $OPENSSL_PREFIX"
    for stem in libcrypto libssl; do
      src="$(ls "$OPENSSL_PREFIX"/lib/${stem}.*.dylib 2>/dev/null | grep -E "/${stem}\.[0-9]+\.dylib$" | head -1)" || true
      [[ -z "$src" ]] && src="$(ls "$OPENSSL_PREFIX"/lib/${stem}.*.dylib 2>/dev/null | head -1)" || true
      [[ -z "$src" ]] && { echo "ERROR: OpenSSL lib $stem not found in $OPENSSL_PREFIX/lib" >&2; exit 1; }
      cp -L "$src" "$BUNDLE_ROOT/$LIB_SUBDIR/$(basename "$src")"
      chmod u+w "$BUNDLE_ROOT/$LIB_SUBDIR/$(basename "$src")"
      install_name_tool -id "@rpath/$(basename "$src")" "$BUNDLE_ROOT/$LIB_SUBDIR/$(basename "$src")"
    done
    relocate_ssl() {
      local f="$1" anchor="$2"
      otool -L "$f" | awk 'NR>1{print $1}' | while read -r dep; do
        case "$dep" in
          "$OPENSSL_PREFIX"/*)
            install_name_tool -change "$dep" "$anchor/$(basename "$dep")" "$f" 2>/dev/null || true ;;
        esac
      done
    }
    # every dylib and contrib module in lib/postgresql (libpq, pgcrypto.so,
    # sslinfo.so, the two bundled openssl libs) references siblings -> @loader_path.
    for l in "$BUNDLE_ROOT/$LIB_SUBDIR"/*.dylib "$BUNDLE_ROOT/$LIB_SUBDIR"/*.so; do
      [[ -f "$l" ]] && relocate_ssl "$l" "@loader_path"
    done
    for binfile in "$BUNDLE_ROOT"/bin/*; do
      [[ -x "$binfile" && ! -d "$binfile" ]] || continue
      relocate_ssl "$binfile" "@rpath"
    done
    echo "✅ OpenSSL bundled: $(ls "$BUNDLE_ROOT/$LIB_SUBDIR"/lib{ssl,crypto}.*.dylib | xargs -n1 basename | tr '\n' ' ')"
  )

  # ---- macOS re-sign (MANDATORY on Apple Silicon) ----
  # install_name_tool invalidates the Mach-O code signature; arm64 macOS
  # then SIGKILLs the binary/dylib on load ("Killed: 9", no output - NOT
  # a dyld 'library not loaded' error). Ad-hoc re-sign every Mach-O the
  # rpath/ICU/OpenSSL fixups touched. The committed recipe's fix_rpath.sh
  # omits this.
  (
    cd "$PREFIX"
    for f in bin/* lib/postgresql/*.dylib lib/postgresql/*.so; do
      [[ -f "$f" ]] || continue
      file "$f" | grep -q 'Mach-O' || continue
      codesign --force --sign - "$f" 2>/dev/null || true
    done
  )

  # ---- verify contrib extensions exist (recipe §3.2 step 13) ----
  # a broken `make -C contrib install` would otherwise ship an artifact
  # silently missing ltree/tablefunc, which Steampipe loads. The loadable
  # module suffix follows PostgreSQL's DLSUFFIX: .so on Linux and PG<=17
  # macOS, but .dylib on macOS PG18 (src/Makefile.global). Accept either -
  # this check is for a *missing* module, not the suffix.
  # NOTE: Steampipe expects .so; a from-source PG18 build on macOS emits
  # .dylib. That is a packaging decision, deliberately NOT forced here. For
  # PG14 DLSUFFIX is .so and this is moot.
  for ext in ltree tablefunc; do
    { [[ -f "$PREFIX/lib/postgresql/${ext}.so" || -f "$PREFIX/lib/postgresql/${ext}.dylib" ]] \
      && [[ -f "$PREFIX/share/postgresql/extension/${ext}.control" ]]; } \
      || { echo "ERROR: required extension '$ext' missing after contrib build (no lib/postgresql/${ext}.{so,dylib} or share/postgresql/extension/${ext}.control)" >&2; exit 1; }
  done

  # ---- macOS pack: design doc §3.4 ----
  ( cd "$PREFIX" && tar --disable-copyfile --exclude='._*' -cJf "$OUTPUT_DIR/$TARFILE" bin lib share )

else
  # ---- Linux: design doc §3.6 ----
  export LDFLAGS='-Wl,-rpath,$ORIGIN/../lib/postgresql -Wl,--enable-new-dtags'

  # PG16+ requires --with-icu at configure time (PG18 hard-fails
  # without it). Mirror of the macOS ICU-detection block above; on
  # Linux/Ubuntu libicu-dev provides icu-uc.pc / icu-i18n.pc, so detect
  # via pkg-config (vs Homebrew prefix on macOS).
  PG_MAJOR_LC="${PG_VERSION%%.*}"
  ICU_CONFIGURE=()
  if [[ "$PG_MAJOR_LC" -ge 16 ]]; then
    if ! pkg-config --exists icu-uc icu-i18n 2>/dev/null; then
      echo "ERROR: PostgreSQL $PG_VERSION needs ICU but icu-uc/icu-i18n pkg-config not found; install libicu-dev" >&2
      exit 1
    fi
    echo "== PG$PG_MAJOR_LC: building --with-icu (linux) using $(pkg-config --variable=libdir icu-uc)"
    ICU_CONFIGURE=(--with-icu)
  fi

  ./configure \
    --prefix="$PREFIX" \
    --libdir="$PREFIX/lib/postgresql" \
    --datadir="$PREFIX/share/postgresql" \
    --with-openssl \
    --with-includes=/usr/include \
    --with-libraries="/usr/lib/${ARCH}-linux-gnu" \
    ${ICU_CONFIGURE[@]+"${ICU_CONFIGURE[@]}"}

  make -j"$(nproc)"
  make install
  make -C contrib -j"$(nproc)"
  make -C contrib install

  # Keep only the 5 binaries Steampipe ships, as in the macOS prune above;
  # otherwise the .txz carries ~30 unused binaries (clusterdb, pgbench,
  # pg_upgrade, psql, ...).
  ( cd "$PREFIX/bin"
    for b in *; do
      case "$b" in
        initdb|pg_ctl|pg_dump|pg_restore|postgres) ;;
        *) rm -f "$b" ;;
      esac
    done
  )

  ( cd "$PREFIX"
    for f in bin/*; do
      if [[ -x "$f" ]] && file "$f" | grep -q ELF; then
        patchelf --set-rpath '$ORIGIN/../lib/postgresql' "$f"
      fi
    done
  )
  # ---- Linux ICU bundling (PG16+) ----
  # ELF resolves by soname via rpath, so bundling = drop the 3 ICU
  # .so.<major> into lib/postgresql (bins already have
  # $ORIGIN/../lib/postgresql rpath) and give the ICU libs an $ORIGIN
  # rpath so icu->icu resolves within the bundle.
  PG_MAJOR_L="${PG_VERSION%%.*}"
  if [[ "$PG_MAJOR_L" -ge 16 ]]; then
    ICU_LIBDIR="$(pkg-config --variable=libdir icu-uc 2>/dev/null || echo /usr/lib/${ARCH}-linux-gnu)"
    for stem in libicudata libicuuc libicui18n; do
      # `|| true`: pipefail + bare assignment would abort under set -e on
      # a grep no-match before the fallback/error below could run.
      src="$(ls "$ICU_LIBDIR"/${stem}.so.* 2>/dev/null | grep -E "/${stem}\.so\.[0-9]+$" | head -1)" || true
      [[ -z "$src" ]] && src="$(ls "$ICU_LIBDIR"/${stem}.so.* 2>/dev/null | head -1)" || true
      [[ -z "$src" ]] && { echo "ERROR: ICU lib $stem not found in $ICU_LIBDIR" >&2; exit 1; }
      cp -L "$src" "$PREFIX/lib/postgresql/$(basename "$src")"
      patchelf --set-rpath '$ORIGIN' "$PREFIX/lib/postgresql/$(basename "$src")" 2>/dev/null || true
    done
    echo "✅ ICU bundled (linux): $(ls "$PREFIX"/lib/postgresql/libicu*.so.* | xargs -n1 basename | tr '\n' ' ')"
  fi

  # ---- Linux OpenSSL bundling (PG built --with-openssl) ----
  # Same gap as ICU: postgres/initdb NEED libssl.so.3 + libcrypto.so.3 by
  # soname, resolved from the system - absent in minimal/slim images
  # ("error while loading shared libraries: libssl.so.3"). Drop both into
  # lib/postgresql (bins already have the $ORIGIN/../lib/postgresql rpath)
  # and give them an $ORIGIN rpath so libssl->libcrypto resolves in-bundle
  # (Linux RUNPATH is not transitive). The `*.so` contrib-rpath block below
  # does NOT match these `.so.3` names, so they are patchelf'd here.
  SSL_LIBDIR="/usr/lib/${ARCH}-linux-gnu"
  for stem in libcrypto libssl; do
    src="$(ls "$SSL_LIBDIR"/${stem}.so.* 2>/dev/null | grep -E "/${stem}\.so\.[0-9]+$" | head -1)" || true
    [[ -z "$src" ]] && src="$(ls "$SSL_LIBDIR"/${stem}.so.* 2>/dev/null | head -1)" || true
    [[ -z "$src" ]] && { echo "ERROR: OpenSSL lib $stem not found in $SSL_LIBDIR" >&2; exit 1; }
    cp -L "$src" "$PREFIX/lib/postgresql/$(basename "$src")"
    patchelf --set-rpath '$ORIGIN' "$PREFIX/lib/postgresql/$(basename "$src")" 2>/dev/null || true
  done
  echo "✅ OpenSSL bundled (linux): $(ls "$PREFIX"/lib/postgresql/lib{ssl,crypto}.so.* | xargs -n1 basename | tr '\n' ' ')"

  # Fix RUNPATH on contrib `.so` files (ltree, tablefunc, hstore, etc.).
  # PG's make eats `$O` from `$ORIGIN` in our LDFLAGS, so the linker writes
  # a broken `RIGIN/../lib/postgresql:<build-host-libdir>` RUNPATH that
  # resolves nowhere on a user's machine (see `readelf -d` on ltree.so
  # without this block). bin/* already gets
  # patchelf'd above; ICU libs were patchelf'd in the bundling block. This
  # block covers the contrib `.so` files in between. The glob `*.so` matches
  # contribs but NOT bundled ICU (`libicu*.so.78`), so it's safe to run
  # unconditionally and idempotent vs the ICU block. It also matches the
  # libpq.so dev symlink, and patchelf follows it to libpq.so.5.x: that is
  # what gives libpq its $ORIGIN RUNPATH, so keep the symlink.
  # No user-visible breakage today (shipped contribs only NEED libc/libm,
  # which the system loader finds), but the build-host absolute path in the
  # RUNPATH is wrong-on-its-face and any future contrib that links a
  # bundled lib would fail.
  ( cd "$PREFIX"
    for f in lib/postgresql/*.so; do
      [[ -f "$f" ]] || continue
      patchelf --set-rpath '$ORIGIN' "$f"
    done
  )

  rm -rf "$PREFIX/include"

  # ---- verify contrib extensions exist (recipe §3.2 step 13) ----
  # Linux DLSUFFIX is .so; accept .dylib too for symmetry with the macOS
  # path. This catches a *missing* contrib module, not the suffix.
  for ext in ltree tablefunc; do
    { [[ -f "$PREFIX/lib/postgresql/${ext}.so" || -f "$PREFIX/lib/postgresql/${ext}.dylib" ]] \
      && [[ -f "$PREFIX/share/postgresql/extension/${ext}.control" ]]; } \
      || { echo "ERROR: required extension '$ext' missing after contrib build (no lib/postgresql/${ext}.{so,dylib} or share/postgresql/extension/${ext}.control)" >&2; exit 1; }
  done

  # --hard-dereference stores repeated hard links once; symlinks are still
  # archived as symlinks.
  ( cd "$PREFIX" && tar --hard-dereference -cJf "$OUTPUT_DIR/$TARFILE" bin lib share )
fi

echo "== done: $OUTPUT_DIR/$TARFILE"
ls -la "$OUTPUT_DIR/$TARFILE"
