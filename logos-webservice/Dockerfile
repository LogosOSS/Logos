# Both compiler and runtime use the same verified Temurin security release.
FROM maven:3-eclipse-temurin-26@sha256:69a6c37f0a91fca2c9d0cdd684c9c0ea7b1bc00d4196749c24440b2e02ad163d AS java-runtime
COPY install-temurin.sh /tmp/install-temurin.sh
RUN sh /tmp/install-temurin.sh jre

FROM maven:3-eclipse-temurin-26@sha256:69a6c37f0a91fca2c9d0cdd684c9c0ea7b1bc00d4196749c24440b2e02ad163d AS maven-project
# Official Temurin archives carry the patch before the base images are rebuilt.
COPY install-temurin.sh /tmp/install-temurin.sh
RUN sh /tmp/install-temurin.sh jdk && rm /tmp/install-temurin.sh
ENV JAVA_VERSION=jdk-25.0.5.1+2
# Allow cold CI builds more time to recover from transient Maven Central
# throttling. Resolver honors Retry-After and still fails when retries run out.
ENV MAVEN_ARGS="-Daether.transport.http.retryHandler.count=5"
WORKDIR /build
COPY pom.xml .

# Maven caches missing releases. Recheck Central once if resolution failed.
RUN --mount=type=cache,target=/root/.m2 mvn -B -q dependency:go-offline \
    || { sleep 5 && mvn -B -q -U dependency:go-offline; }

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
# apt installs exact versions from a fixed Ubuntu archive snapshot, so every
# build gets the same packages; bump APT_SNAPSHOT, the pins and the base image
# digest together. Snapshot lists are older than their Valid-Until date by
# design, hence the apt setting. These runtime packages are all in main.
ARG APT_SNAPSHOT=20261117T000000Z
# Only the snapshot serves repository metadata. APT may fetch a missing .deb
# from the Ubuntu package pool using the SHA-256 from those signed indexes.
RUN case "$(dpkg --print-architecture)" in \
      amd64|i386) pool=https://archive.ubuntu.com/ubuntu ;; \
      *) pool=https://ports.ubuntu.com/ubuntu-ports ;; \
    esac \
  && printf 'https://snapshot.ubuntu.com/ubuntu/%s/\tpriority:1\n%s/\tpriority:2 type:deb\n' \
       "$APT_SNAPSHOT" "$pool" > /etc/apt/ubuntu-snapshot.mirrors \
  && sed -i -E \
       -e 's#^URIs: .*#URIs: mirror+file:/etc/apt/ubuntu-snapshot.mirrors#' \
       -e 's/^Components:.*/Components: main/' /etc/apt/sources.list.d/ubuntu.sources \
  && printf 'Acquire::Check-Valid-Until "false";\nAcquire::Retries "3";\n' > /etc/apt/apt.conf.d/99snapshot

RUN apt-get update -o APT::Update::Error-Mode=any \
  && apt-get install -y --no-install-recommends \
       git=1:2.43.0-1ubuntu7.4 openssh-client=1:9.6p1-3ubuntu13.20 \
       ca-certificates=20260816ubuntu0.24.04.2 \
  && rm -rf /var/lib/apt/lists/*
WORKDIR /app
COPY --from=builder /build/extracted/ ./
RUN groupadd --system --gid 10001 logos \
  && useradd --uid 10001 --gid logos --create-home --no-log-init logos
ENV HOME=/home/logos
USER 10001:10001
EXPOSE 8081
ENTRYPOINT ["java", "-jar", "app.jar"]
