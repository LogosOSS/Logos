FROM rust:1.100.1-bookworm@sha256:ee8a3230f0354f37138a93947f3e75893448215e160623e125340aa2da114b1d AS build
WORKDIR /src
COPY Cargo.toml Cargo.lock ./
COPY src/ src/
RUN cargo test --locked --release && cargo build --locked --release

FROM scratch
COPY --from=build /src/target/release/logos-aisim-lane /logos-aisim-lane
