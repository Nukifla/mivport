FROM golang:1.26-trixie AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /mivport ./cmd/mivport && mkdir /media-empty

FROM gcr.io/distroless/static-debian12
COPY --from=build /mivport /mivport
# Owned by nonroot so a fresh named volume mounted here is writable.
COPY --from=build --chown=65532:65532 /media-empty /media
USER nonroot
EXPOSE 8080
ENTRYPOINT ["/mivport"]
CMD ["serve"]
