# Runtime image only: GoReleaser builds the static binary and passes it in the
# build context under $TARGETPLATFORM/ (see dockers_v2 in .goreleaser.yaml).
# distroless/static has no shell or package manager; the nonroot tag runs as
# UID 65532. The digest is pinned and kept current by Dependabot.
FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

ARG TARGETPLATFORM

COPY $TARGETPLATFORM/mailboxd /usr/local/bin/mailboxd

USER nonroot:nonroot

# Where the messages go (BLOB_DIR). A new Docker volume takes the owner of this
# directory; without it the volume would be root's and the service could not write.
WORKDIR /var/lib/bunmail-mailbox

# IMAPS (implicit TLS). Port 993 binds as non-root because Docker's default
# net.ipv4.ip_unprivileged_port_start is 0 inside the container namespace.
EXPOSE 993

ENTRYPOINT ["/usr/local/bin/mailboxd"]
