FROM rust:1.94.0-bookworm@sha256:365468470075493dc4583f47387001854321c5a8583ea9604b297e67f01c5a4f AS build
WORKDIR /src
COPY Cargo.toml Cargo.lock ./
COPY src/ src/
RUN cargo test --locked --release && cargo build --locked --release

FROM scratch
COPY --from=build /src/target/release/logos-aisim-lane /logos-aisim-lane
