FROM scratch
COPY .bin/p3 /usr/local/bin/p3
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/p3"]
