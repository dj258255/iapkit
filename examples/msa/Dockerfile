# MSA 예제 서비스(appserver, orders) 이미지. 빌드 맥락은 이 폴더:
#   docker build --build-arg APP=orders -t iapkit-msa-orders examples/msa
FROM golang:1.27-alpine AS build
ARG APP
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -o /out/app ./${APP} && mkdir -p /out/data

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/app /app
# 꺼내 가기 커서를 적는 곳(orders, OUTLET=pull). 이름 붙은 볼륨이 이 소유권을 물려받는다
COPY --from=build --chown=65532:65532 /out/data /data
USER nonroot
ENTRYPOINT ["/app"]
