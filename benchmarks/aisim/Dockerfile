FROM rust:1.100.1-bookworm@sha256:e8e9a26557403bec5a37ba8b0c3f57ec0992f984ade7dee820071ab418a86b85 AS build
WORKDIR /src
COPY Cargo.toml Cargo.lock ./
COPY src/ src/
RUN cargo test --locked --release && cargo build --locked --release

FROM scratch
COPY --from=build /src/target/release/logos-aisim-lane /logos-aisim-lane
