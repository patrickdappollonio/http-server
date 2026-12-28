FROM rust:1.100.1-alpine3.24 AS builder

WORKDIR /src
COPY Cargo.toml Cargo.lock ./

# +crt-static produces a self-contained musl binary; --target keeps RUSTFLAGS off host proc-macros.
ENV RUSTFLAGS="-C target-feature=+crt-static"

# Pre-compile dependencies against placeholder entrypoints so source-only edits skip dependency rebuilds.
RUN TARGET=$(rustc -vV | awk '/^host:/{print $2}') \
    && test -n "$TARGET" \
    && mkdir -p src \
    && printf 'pub fn _placeholder() {}\n' > src/lib.rs \
    && printf 'fn main() {}\n' > src/main.rs \
    && cargo build --release --locked --target "$TARGET" --bin http-server \
    && rm -rf src

COPY src ./src
COPY assets ./assets

# Clean only this package so Cargo rebuilds against real sources rather than placeholder artifacts.
RUN TARGET=$(rustc -vV | awk '/^host:/{print $2}') \
    && test -n "$TARGET" \
    && cargo clean -p http-server --release --target "$TARGET" \
    && cargo build --release --locked --target "$TARGET" --bin http-server \
    && mkdir -p /out \
    && cp "target/$TARGET/release/http-server" /out/http-server \
    && phdrs=$(readelf -l /out/http-server) \
    && ! printf '%s\n' "$phdrs" | grep -q 'INTERP' \
    && dyn=$(readelf -d /out/http-server) \
    && ! printf '%s\n' "$dyn" | grep -q '(NEEDED)' \
    && grep '^nobody:' /etc/passwd > /etc/nobody

FROM scratch
WORKDIR /html
COPY --from=builder /etc/nobody /etc/passwd
COPY --from=builder --chmod=0755 /out/http-server /http-server
USER nobody
EXPOSE 5000
ENTRYPOINT ["/http-server"]
