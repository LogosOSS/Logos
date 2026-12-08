# Both compiler and runtime use the same verified Temurin security release.
FROM maven:3-eclipse-temurin-27@sha256:6cf6dbf7adbc1b36134edad7a1f0f0b3c1b2426f0ad9d1816e8aced6cee814c8 AS java-runtime
COPY install-temurin.sh /tmp/install-temurin.sh
RUN sh /tmp/install-temurin.sh jre

FROM maven:3-eclipse-temurin-27@sha256:6cf6dbf7adbc1b36134edad7a1f0f0b3c1b2426f0ad9d1816e8aced6cee814c8 AS maven-project
# Official Temurin archives carry the patch before the base images are rebuilt.
COPY install-temurin.sh /tmp/install-temurin.sh
RUN sh /tmp/install-temurin.sh jdk && rm /tmp/install-temurin.sh
ENV JAVA_VERSION=jdk-25.0.5.1+2
# Fail over to a mirror quickly instead of retrying a refusing Central for long.
ENV MAVEN_ARGS="-Daether.transport.http.retryHandler.count=2"
COPY maven-central /opt/maven-central
WORKDIR /build
COPY pom.xml .

RUN --mount=type=cache,target=/root/.m2 /opt/maven-central/mvn.sh -B -q dependency:go-offline

FROM maven-project AS e2e-jdbc
# Reuse the service's resolved dependencies when building the migration image.
RUN --mount=type=cache,target=/root/.m2 /opt/maven-central/mvn.sh -B -q dependency:copy-dependencies \
    -DincludeScope=runtime -DincludeGroupIds=org.postgresql -DincludeArtifactIds=postgresql -DoutputDirectory=/jdbc

FROM liquibase/liquibase:5.0.4 AS e2e-migrate
COPY --from=e2e-jdbc /jdbc/postgresql-*.jar /liquibase/lib/

FROM maven-project AS builder
COPY src ./src
RUN --mount=type=cache,target=/root/.m2 /opt/maven-central/mvn.sh -B -q package -DskipTests
# Extract dependencies at build time so the JVM loads them directly from disk.
RUN java -Djarmode=tools -jar target/*.war extract --destination /build/extracted --application-filename app.jar

FROM eclipse-temurin:25-jre-noble@sha256:22979b66470fe2b26bfe2716793388ddcc131cc6965772f1d0383c8154138fdd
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
  && useradd --uid 10001 --gid logos --create-home --no-log-init logos \
  && install -d -o 10001 -g 10001 -m 0700 /var/lib/logos/repo-credentials
ENV HOME=/home/logos
USER 10001:10001
EXPOSE 8081
ENTRYPOINT ["java", "-jar", "app.jar"]
