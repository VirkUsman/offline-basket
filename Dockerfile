FROM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/basketd ./cmd/basketd

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /out/basketd /basketd
EXPOSE 8080
# Header auth is for local runs only, and the binary refuses to start without
# being asked for it by name. Replace this with real token verification before
# putting the container anywhere public.
ENTRYPOINT ["/basketd", "-insecure-header-auth"]
