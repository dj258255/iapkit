# Kafka 중계기 이미지. 빌드 맥락은 저장소 맨 위여야 한다(kafka/go.mod가 ../를 가리킨다):
#   docker build -f kafka/Dockerfile -t iapkit-kafka-relay .
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
COPY kafka/go.mod kafka/go.sum ./kafka/
RUN cd kafka && go mod download
COPY . .
RUN cd kafka && CGO_ENABLED=0 go build -trimpath -o /out/iapkit-kafka-relay ./cmd/iapkit-kafka-relay

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/iapkit-kafka-relay /iapkit-kafka-relay
USER nonroot
ENTRYPOINT ["/iapkit-kafka-relay"]
