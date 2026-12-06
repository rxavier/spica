#!/bin/bash
#
# Build a static streaming_extractor_music from the exact Essentia commit used
# by AcousticBrainz's 2.1_beta2 release, with Spica's decode-once patch.
#
# This runs only inside the `extractor` stage of the worker image. It is
# x86_64-only: AcousticBrainz never published an arm64 extractor, and the
# patched source is pinned to the x86_64-era libav. On other architectures the
# stage exits without producing a binary, and the worker falls back to the
# runtime fetch (which reports the unsupported platform).
#
# Sources are pinned by URL + SHA-256; the Essentia pin is the commit itself.
set -euo pipefail

if [ "$(uname -m)" != "x86_64" ]; then
    echo "extractor: skipping x86_64 source build on $(uname -m)"
    mkdir -p /out
    exit 0
fi

# Debian buster is EOL; use the archive and install only the build toolchain.
# This never reaches the final image.
cat > /etc/apt/sources.list <<EOF
deb http://archive.debian.org/debian buster main
deb http://archive.debian.org/debian-security buster/updates main
EOF
apt-get -o Acquire::Check-Valid-Until=false update -qq
DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
    build-essential cmake pkg-config curl ca-certificates patch file \
    yasm zlib1g-dev libeigen3-dev >/dev/null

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

echo "extractor: source dependencies"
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
    ./configure --prefix="$deps" --enable-float --enable-sse2 \
        --disable-shared --enable-static --disable-fortran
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
    ./configure $LIBAV_AUDIO_FLAGS --prefix="$deps" \
        --disable-shared --enable-static
    make -j"$jobs"
    make install
)

echo "extractor: libsamplerate"
tar xzf "$src/libsamplerate-0.1.8.tar.gz" -C "$src"
(
    cd "$src/libsamplerate-0.1.8"
    ./configure --prefix="$deps" --disable-shared --enable-static \
        --disable-fftw --disable-sndfile
    make -j"$jobs"
    make install
)

echo "extractor: taglib"
tar xzf "$src/taglib-1.9.1.tar.gz" -C "$src"
(
    cd "$src/taglib-1.9.1"
    mkdir -p build && cd build
    cmake -DCMAKE_INSTALL_PREFIX="$deps" -DCMAKE_BUILD_TYPE=Release \
        -DENABLE_STATIC=ON -DCMAKE_CXX_FLAGS=-fPIC ..
    make -j"$jobs"
    make install
)
mkdir -p "$deps/lib/pkgconfig"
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
Libs.private: -lz
EOF

echo "extractor: libyaml"
tar xzf "$src/yaml-0.1.5.tar.gz" -C "$src"
(
    cd "$src/yaml-0.1.5"
    CFLAGS="-DYAML_DECLARE_STATIC -fPIC" ./configure --prefix="$deps" \
        --disable-shared --enable-static
    make -j"$jobs"
    make install
)

echo "extractor: essentia e3940c0"
(
    cd "$essentia"
    patch -p1 < /build/decode-once.patch

    # --with-static-examples looks for the dependency pkg-config files here.
    mkdir -p packaging/debian_3rdparty/lib
    ln -sfn "$deps/lib/pkgconfig" packaging/debian_3rdparty/lib/pkgconfig

    export CXXFLAGS="-fpermissive -O3 -msse4.2 -ffp-contract=off"
    ./waf configure --mode=release --with-static-examples \
        --with-example=streaming_extractor_music --prefix=/work/install
    ./waf -j"$jobs"
)

install -m 0755 "$essentia/build/src/examples/streaming_extractor_music" \
    "$out/streaming_extractor_music"
strip -s "$out/streaming_extractor_music"

if ! file "$out/streaming_extractor_music" | grep -q "statically linked"; then
    echo "extractor: build is not statically linked" >&2
    exit 1
fi

echo "extractor: wrote $out/streaming_extractor_music"
