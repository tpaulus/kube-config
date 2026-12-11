FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY *.go ./
COPY templates/ ./templates/
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /enrollment .

FROM gcr.io/distroless/static:nonroot
COPY --from=build /enrollment /enrollment
USER 65532:65532
EXPOSE 8080
ENTRYPOINT ["/enrollment"]
