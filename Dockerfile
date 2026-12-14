# Built by goreleaser (dockers_v2): each per-platform build context holds only
# that platform's prebuilt binary as <os>/<arch>/kagent-matrix-connector, so nothing runs here.
ARG DISTROLESS=gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab

FROM ${DISTROLESS}
ARG TARGETPLATFORM
COPY ${TARGETPLATFORM}/kagent-matrix-connector /kagent-matrix-connector
USER nonroot
EXPOSE 8080 8081 9090
ENTRYPOINT ["/kagent-matrix-connector"]
CMD ["serve"]
