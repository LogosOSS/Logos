FROM scratch AS answer-encoder
WORKDIR /model
# Same Apache-2.0 embedding model used by the answer_cache seed command.
ADD --checksum=sha256:53aa51172d142c89d9012cce15ae4d6cc0ca6895895114379cacb4fab128d9db --chmod=0444 https://huggingface.co/sentence-transformers/all-MiniLM-L6-v2/resolve/1110a243fdf4706b3f48f1d95db1a4f5529b4d41/model.safetensors /model/model.safetensors
ADD --checksum=sha256:07eced375cec144d27c900241f3e339478dec958f92fddbc551f295c992038a3 --chmod=0444 https://huggingface.co/sentence-transformers/all-MiniLM-L6-v2/resolve/1110a243fdf4706b3f48f1d95db1a4f5529b4d41/vocab.txt /model/vocab.txt
ADD --checksum=sha256:dcd602d2fd35c203a247304a06fec6654a12f7941b739f9221a064fe8dc3b7f0 --chmod=0444 https://huggingface.co/sentence-transformers/all-MiniLM-L6-v2/resolve/1110a243fdf4706b3f48f1d95db1a4f5529b4d41/README.md /model/README.md
COPY licenses/Apache-2.0.txt /model/LICENSE

FROM golang:1.26.11-alpine@sha256:ecb67f987aa1a57794c91d19ade7ae0209f2f0f5496aaef9e6ae85ddf92d02ab AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY minilm ./minilm
COPY answerreuse ./answerreuse
COPY credentials ./credentials
COPY modelnames ./modelnames
COPY billingcounts ./billingcounts
COPY effort ./effort
COPY testdata ./testdata
RUN --mount=from=answer-encoder,source=/model,target=/answer-encoder,ro LOGOS_ANSWER_ENCODER_DIR=/answer-encoder go test ./... && CGO_ENABLED=0 go build -trimpath -o /gateway .

FROM alpine:3.24.0@sha256:a2d49ea686c2adfe3c992e47dc3b5e7fa6e6b5055609400dc2acaeb241c829f4
COPY --from=build /etc/ssl/certs/ca-certificates.crt /etc/ssl/certs/ca-certificates.crt
COPY --from=build /gateway /usr/local/bin/logos-gateway
COPY --from=answer-encoder /model /usr/share/logos/all-MiniLM-L6-v2
USER 65532:65532
RUN test -r /usr/share/logos/all-MiniLM-L6-v2/model.safetensors && test -r /usr/share/logos/all-MiniLM-L6-v2/vocab.txt
EXPOSE 8081
HEALTHCHECK --interval=5s --timeout=2s CMD wget -q --spider http://127.0.0.1:8081/health
ENTRYPOINT ["/usr/local/bin/logos-gateway"]
