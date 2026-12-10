# 단독 서버 이미지. 빌드 맥락은 저장소 맨 위여야 한다(맨 위 go.mod를 쓴다):
#   docker build -f standalone/Dockerfile -t iapkit-server .
FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /out/iapkit-server ./standalone

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/iapkit-server /iapkit-server
COPY standalone/catalog.example.json /etc/iapkit/catalog.example.json
USER nonroot
EXPOSE 8080
ENTRYPOINT ["/iapkit-server"]
