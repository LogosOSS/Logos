# Both compiler and runtime use the same verified Temurin security release.
FROM maven:3-eclipse-temurin-26@sha256:69a6c37f0a91fca2c9d0cdd684c9c0ea7b1bc00d4196749c24440b2e02ad163d AS java-runtime
COPY install-temurin.sh /tmp/install-temurin.sh
RUN sh /tmp/install-temurin.sh jre

FROM maven:3-eclipse-temurin-26@sha256:69a6c37f0a91fca2c9d0cdd684c9c0ea7b1bc00d4196749c24440b2e02ad163d AS maven-project
# Official Temurin archives carry the patch before the base images are rebuilt.
COPY install-temurin.sh /tmp/install-temurin.sh
RUN sh /tmp/install-temurin.sh jdk && rm /tmp/install-temurin.sh
ENV JAVA_VERSION=jdk-25.0.5.1+2
# A CI runner starts with an empty Maven cache and fetches every artifact from
# Central, which answers bursts from shared runner addresses with HTTP 429.
# Fewer parallel requests keep a cold build under that limit; the retries wait
# longer (Resolver honors Retry-After) and still fail when they run out.
ENV MAVEN_ARGS="-Daether.connector.basic.downstreamThreads=2 \
 -Daether.dependencyCollector.bf.threads=2 \
 -Daether.metadataResolver.threads=2 \
 -Daether.transport.http.retryHandler.count=8 \
 -Daether.transport.http.retryHandler.interval=10000 \
 -Daether.transport.http.retryHandler.intervalMax=120000"
WORKDIR /build
COPY pom.xml .

# Maven caches missing releases. Recheck Central once, after a pause that lets
# its rate limit recover, if resolution failed.
RUN --mount=type=cache,target=/root/.m2 mvn -B -q dependency:go-offline \
    || { sleep 60 && mvn -B -q -U dependency:go-offline; }

FROM maven-project AS e2e-jdbc
# Reuse the service's resolved dependencies when building the migration image.
RUN --mount=type=cache,target=/root/.m2 mvn -B -q dependency:copy-dependencies \
    -DincludeScope=runtime -DincludeGroupIds=org.postgresql -DincludeArtifactIds=postgresql -DoutputDirectory=/jdbc

FROM liquibase/liquibase:5.0.4 AS e2e-migrate
COPY --from=e2e-jdbc /jdbc/postgresql-*.jar /liquibase/lib/

FROM maven-project AS builder
COPY src ./src
RUN --mount=type=cache,target=/root/.m2 mvn package -DskipTests -q
# Extract dependencies at build time so the JVM loads them directly from disk.
RUN java -Djarmode=tools -jar target/*.war extract --destination /build/extracted --application-filename app.jar

FROM eclipse-temurin:25-jre-noble@sha256:f3dd0838e69b881cc382237d5901e74ae3705b1056ad964b2e0e523b174fef99
RUN rm -rf /opt/java/openjdk
COPY --from=java-runtime /opt/java/openjdk /opt/java/openjdk
ENV JAVA_VERSION=jdk-25.0.5.1+2
# The runtime packages come from the current Ubuntu archive without version
# pins: the archive drops a superseded version from its indexes and its pool,
# and the snapshot service that keeps them failed builds for hours with 502/503.
# The base image stays pinned by digest; apt verifies the archive's signatures.
RUN apt-get update -o APT::Update::Error-Mode=any \
  && apt-get install -y --no-install-recommends git openssh-client ca-certificates \
  && rm -rf /var/lib/apt/lists/*
WORKDIR /app
COPY --from=builder /build/extracted/ ./
RUN groupadd --system --gid 10001 logos \
  && useradd --uid 10001 --gid logos --create-home --no-log-init logos
ENV HOME=/home/logos
USER 10001:10001
EXPOSE 8081
ENTRYPOINT ["java", "-jar", "app.jar"]
