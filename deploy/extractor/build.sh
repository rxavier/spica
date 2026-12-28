#!/bin/bash
#
# Build a static streaming_extractor_music from the exact Essentia commit used
# by AcousticBrainz's 2.1_beta2 release, with Spica's decode-once and portable
# compiler-flag patches.
#
# This runs only inside the `extractor` stage of the worker image. It supports
# x86_64 and aarch64 (arm64 is experimental); other architectures exit without a
# binary and the worker falls back to the runtime fetch.
#
# Sources are pinned by URL + SHA-256; the Essentia pin is the commit itself.
set -euo pipefail

target_arch="${SPICA_BUILD_TARGETARCH:-${TARGETARCH:-$(uname -m)}}"
case "$target_arch" in
    amd64|x86_64) target_arch="x86_64" ;;
    arm64|aarch64) target_arch="aarch64" ;;
    *)
        echo "extractor: skipping unsupported architecture $target_arch"
        mkdir -p /out
        exit 0
        ;;
esac

host_arch="$(uname -m)"
case "$host_arch" in
    amd64|x86_64) host_arch="x86_64" ;;
    arm64|aarch64) host_arch="aarch64" ;;
esac

cross=0
cross_prefix=""
host_config=()
if [ "$host_arch" != "$target_arch" ]; then
    cross=1
    if [ "$target_arch" = "aarch64" ] && [ "$host_arch" = "x86_64" ]; then
        cross_prefix="aarch64-linux-gnu-"
        host_triple="aarch64-linux-gnu"
        build_triple="x86_64-pc-linux-gnu"
    elif [ "$target_arch" = "x86_64" ] && [ "$host_arch" = "aarch64" ]; then
        cross_prefix="x86_64-linux-gnu-"
        host_triple="x86_64-linux-gnu"
        build_triple="aarch64-unknown-linux-gnu"
    else
        echo "extractor: skipping unsupported cross build $host_arch -> $target_arch"
        mkdir -p /out
        exit 0
    fi
    host_config=(--host="$host_triple" --build="$build_triple")
fi

# Debian buster is EOL; use the archive and install only the build toolchain.
# This never reaches the final image.
cat > /etc/apt/sources.list <<EOF
deb http://archive.debian.org/debian buster main
deb http://archive.debian.org/debian-security buster/updates main
EOF
apt-get -o Acquire::Check-Valid-Until=false update -qq
packages=(build-essential cmake pkg-config curl ca-certificates patch file)
if [ "$cross" -eq 1 ]; then
    if [ "$target_arch" = "aarch64" ]; then
        packages+=(gcc-aarch64-linux-gnu g++-aarch64-linux-gnu libc6-dev-arm64-cross)
    else
        packages+=(gcc-x86-64-linux-gnu g++-x86-64-linux-gnu libc6-dev-amd64-cross)
    fi
else
    packages+=(zlib1g-dev libeigen3-dev)
    if [ "$target_arch" = "x86_64" ]; then
        packages+=(yasm)
    fi
fi
if [ "$target_arch" = "aarch64" ]; then
    packages+=(autotools-dev)
fi
DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
    "${packages[@]}" >/dev/null

if [ "$cross" -eq 0 ]; then
    cc=gcc
    cxx=g++
    ar=ar
    ranlib=ranlib
    strip=strip
    ld=ld
else
    cc="${cross_prefix}gcc"
    cxx="${cross_prefix}g++"
    ar="${cross_prefix}ar"
    ranlib="${cross_prefix}ranlib"
    strip="${cross_prefix}strip"
    ld="${cross_prefix}ld"
fi
export CC="$cc" CXX="$cxx" AR="$ar" RANLIB="$ranlib" STRIP="$strip" LD="$ld"
cc_abs="$(command -v "$cc")"
cxx_abs="$(command -v "$cxx")"
ar_abs="$(command -v "$ar")"
ranlib_abs="$(command -v "$ranlib")"
strip_abs="$(command -v "$strip")"

src=/work/src
deps=/work/3rdparty
out=/out
jobs="${JOBS:-$(nproc)}"
# waf reads JOBS from the environment before it parses -j, so an empty Docker ARG
# (`ARG JOBS=`) makes it crash on int(""). Pin the computed value for it.
export JOBS="$jobs"

mkdir -p "$src" "$deps" "$out"

fetch() {
    url="$1"; file="$2"; sha="$3"
    if [ ! -f "$file" ]; then
        echo "extractor: fetching $url"
        curl -fsSL --retry 3 --connect-timeout 20 "$url" -o "$file.part"
        mv "$file.part" "$file"
    fi
    echo "$sha  $file" | sha256sum -c - >/dev/null
}

echo "extractor: source dependencies ($target_arch)"
fetch "https://github.com/MTG/essentia/archive/e3940c0.tar.gz" \
      "$src/essentia-e3940c0.tar.gz" \
      "c1b7ab1521ae1b351d317c8e50cb86032e9bbad41225f8a6b23f56f2531cb814"
fetch "https://github.com/libav/libav/archive/refs/tags/v0.8.16.tar.gz" \
      "$src/libav-0.8.16.tar.gz" \
      "0ac5e9d467f4ddde03eb920cfd86aff3259d0f94e6c1fefa2b19460258a38428"
fetch "https://www.fftw.org/fftw-3.3.2.tar.gz" \
      "$src/fftw-3.3.2.tar.gz" \
      "b1236a780ca6e66fc5f8eda6ef0665d680e8253d9f01d7bf211b714a50032d01"
fetch "https://taglib.github.io/releases/taglib-1.9.1.tar.gz" \
      "$src/taglib-1.9.1.tar.gz" \
      "72d371cd1419a87ae200447a53bff2be219283071e80fd12337928cc967dc71a"
fetch "https://www.mega-nerd.com/SRC/libsamplerate-0.1.8.tar.gz" \
      "$src/libsamplerate-0.1.8.tar.gz" \
      "93b54bdf46d5e6d2354b7034395fe329c222a966790de34520702bb9642f1c06"
fetch "https://pyyaml.org/download/libyaml/yaml-0.1.5.tar.gz" \
      "$src/yaml-0.1.5.tar.gz" \
      "fa87ee8fb7b936ec04457bc044cd561155e1000a4d25029867752e543c2d3bef"

# The libav step sources this tree's packaging/build_config.sh for the exact
# codec set, so unpack Essentia before building libav. GitHub names the
# directory after the full commit SHA, so discover it instead of assuming.
tar xzf "$src/essentia-e3940c0.tar.gz" -C "$src"
essentia=$(find "$src" -mindepth 1 -maxdepth 1 -type d -name 'essentia-*' -print -quit)
[ -n "$essentia" ] || { echo "extractor: Essentia tree not found" >&2; exit 1; }

echo "extractor: fftw"
tar xzf "$src/fftw-3.3.2.tar.gz" -C "$src"
(
    cd "$src/fftw-3.3.2"
    fftw_args=(--prefix="$deps" --enable-float --disable-shared --enable-static --disable-fortran)
    if [ "$target_arch" = "x86_64" ]; then
        fftw_args+=(--enable-sse2)
    else
        fftw_args+=(--disable-sse2)
    fi
    if [ "$cross" -eq 1 ]; then
        fftw_args+=("${host_config[@]}")
    fi
    ./configure "${fftw_args[@]}"
    make -j"$jobs"
    make install
)

echo "extractor: libav"
tar xzf "$src/libav-0.8.16.tar.gz" -C "$src"
# The Essentia tree carries the exact codec set the extractor expects.
. "$essentia/packaging/build_config.sh"
PREFIX="$deps"
(
    cd "$src/libav-0.8.16"
    libav_args=(--prefix="$deps" --extra-cflags=-fPIC)
    if [ "$cross" -eq 1 ]; then
        libav_args+=(--enable-cross-compile --cross-prefix="$cross_prefix" --target-os=linux)
    fi
    if [ "$target_arch" = "aarch64" ]; then
        # Libav 0.8.16 predates AArch64; its generic C decoder works once the
        # ARM32/x86 assembler paths are disabled.
        libav_args+=(--arch=aarch64 --disable-asm)
    elif [ "$cross" -eq 1 ]; then
        libav_args+=(--arch=x86_64 --disable-asm)
    fi
    ./configure "${libav_args[@]}" $LIBAV_AUDIO_FLAGS
    make -j"$jobs"
    make install
)

echo "extractor: libsamplerate"
tar xzf "$src/libsamplerate-0.1.8.tar.gz" -C "$src"
if [ "$target_arch" = "aarch64" ]; then
    # The bundled config.guess/config.sub predate AArch64.
    cp /usr/share/misc/config.guess /usr/share/misc/config.sub "$src/libsamplerate-0.1.8/Cfg/"
fi
(
    cd "$src/libsamplerate-0.1.8"
    samplerate_args=(--prefix="$deps" --disable-shared --enable-static \
        --disable-fftw --disable-sndfile)
    if [ "$cross" -eq 1 ]; then
        samplerate_args+=("${host_config[@]}")
    fi
    ./configure "${samplerate_args[@]}"
    make -j"$jobs"
    make install
)

echo "extractor: taglib"
tar xzf "$src/taglib-1.9.1.tar.gz" -C "$src"
(
    cd "$src/taglib-1.9.1"
    mkdir -p build && cd build
    taglib_args=(-DCMAKE_INSTALL_PREFIX="$deps" -DCMAKE_BUILD_TYPE=Release \
        -DENABLE_STATIC=ON -DCMAKE_CXX_FLAGS=-fPIC -DBUILD_TESTS=OFF -DBUILD_EXAMPLES=OFF)
    if [ "$cross" -eq 1 ]; then
        toolchain=/tmp/spica-taglib-toolchain.cmake
        cat > "$toolchain" <<EOF
set(CMAKE_SYSTEM_NAME Linux)
set(CMAKE_SYSTEM_PROCESSOR $target_arch)
set(CMAKE_C_COMPILER $cc_abs)
set(CMAKE_CXX_COMPILER $cxx_abs)
set(CMAKE_AR $ar_abs)
set(CMAKE_RANLIB $ranlib_abs)
set(CMAKE_FIND_ROOT_PATH_MODE_PROGRAM NEVER)
set(CMAKE_FIND_ROOT_PATH_MODE_LIBRARY ONLY)
set(CMAKE_FIND_ROOT_PATH_MODE_INCLUDE ONLY)
EOF
        taglib_args+=(-DCMAKE_TOOLCHAIN_FILE="$toolchain" -DCMAKE_DISABLE_FIND_PACKAGE_ZLIB=TRUE)
    fi
    cmake "${taglib_args[@]}" ..
    make -j"$jobs"
    make install
)
mkdir -p "$deps/lib/pkgconfig"
taglib_zlib=""
if [ "$cross" -eq 0 ]; then
    taglib_zlib="-lz"
fi
cat > "$deps/lib/pkgconfig/taglib.pc" <<EOF
prefix=$deps
exec_prefix=\${prefix}
includedir=\${prefix}/include
libdir=\${exec_prefix}/lib

Name: TagLib
Description: Audio meta-data library
Requires:
Version: 1.9.1
Cflags: -I\${includedir}
Libs: -L\${libdir} -ltag
Libs.private: $taglib_zlib
EOF

echo "extractor: libyaml"
tar xzf "$src/yaml-0.1.5.tar.gz" -C "$src"
(
    cd "$src/yaml-0.1.5"
    yaml_args=(--prefix="$deps" --disable-shared --enable-static)
    if [ "$cross" -eq 1 ]; then
        yaml_args+=("${host_config[@]}")
    fi
    CFLAGS="-DYAML_DECLARE_STATIC -fPIC" ./configure "${yaml_args[@]}"
    make -j"$jobs"
    make install
)

echo "extractor: essentia e3940c0 ($target_arch)"
(
    cd "$essentia"
    patch -p1 < /build/decode-once.patch
    patch -p1 < /build/platform-flags.patch

    # --with-static-examples looks for the dependency pkg-config files here.
    mkdir -p packaging/debian_3rdparty/lib
    ln -sfn "$deps/lib/pkgconfig" packaging/debian_3rdparty/lib/pkgconfig

    if [ "$target_arch" = "x86_64" ]; then
        export CXXFLAGS="-fpermissive -O3 -msse4.2 -ffp-contract=off"
    else
        export CXXFLAGS="-fpermissive -O3 -ffp-contract=off"
    fi
    export SPICA_TARGET_ARCH="$target_arch"
    ./waf configure --mode=release --with-static-examples \
        --with-example=streaming_extractor_music --prefix=/work/install
    ./waf -j"$jobs"
)

install -m 0755 "$essentia/build/src/examples/streaming_extractor_music" \
    "$out/streaming_extractor_music"
"$strip_abs" -s "$out/streaming_extractor_music"

if ! file "$out/streaming_extractor_music" | grep -q "statically linked"; then
    echo "extractor: build is not statically linked" >&2
    exit 1
fi

echo "extractor: wrote $out/streaming_extractor_music ($target_arch)"
