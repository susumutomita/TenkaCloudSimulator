# The images that the simulator builds with --aws-support-dir. The build has no
# context, so everything comes from the public images below and from Ubuntu.

FROM docker.io/library/node:24-bookworm-slim@sha256:57701ab7c5e907b8a28c043c4ae5dad66156fc2016bc05602f07d688cf2c0202 AS node

FROM docker.io/library/ubuntu:24.04@sha256:541f4bc68ba6724c7bbf055e3f8e9fd1be134f690a5521a22e7904249ed82f09 AS packages
RUN apt-get update && apt-get install --yes --no-install-recommends qemu-user-static

# agent connects the container of a function to the simulator. It needs node, and
# runs the extensions of an image for another processor.
FROM node AS agent
COPY --from=packages /usr/bin/qemu-aarch64-static /usr/bin/qemu-x86_64-static /usr/bin/

FROM docker.io/amazon/aws-cli@sha256:fb403a66a6ff9d8b166a20c18e6904b04aa25fcf8f27ce748752dcffece394f7 AS aws-cli

FROM docker.io/library/docker:29-dind@sha256:2e5afaf0dca61bfd7da2939d4d446772b9fdcd2f9da0d18a4613d4a454dfb30c AS docker

# build stands for the images of CodeBuild. It has the tools that their build
# commands use most, with one version of each language. They are based on Ubuntu,
# as aws/codebuild/standard is.
FROM docker.io/library/ubuntu:24.04@sha256:541f4bc68ba6724c7bbf055e3f8e9fd1be134f690a5521a22e7904249ed82f09 AS build
RUN apt-get update \
  && apt-get install --yes --no-install-recommends \
    ca-certificates curl g++ git iptables jq make procps python3 python3-pip python3-venv sudo unzip wget xz-utils zip \
  && rm -rf /var/lib/apt/lists/*
COPY --from=node /usr/local/bin/node /usr/local/bin/
COPY --from=node /usr/local/lib/node_modules/npm/ /usr/local/lib/node_modules/npm/
RUN ln -s ../lib/node_modules/npm/bin/npm-cli.js /usr/local/bin/npm \
  && ln -s ../lib/node_modules/npm/bin/npx-cli.js /usr/local/bin/npx
COPY --from=aws-cli /usr/local/aws-cli /usr/local/aws-cli
RUN ln -s /usr/local/aws-cli/v2/current/bin/aws /usr/local/bin/aws
COPY --from=docker \
  /usr/local/bin/containerd-shim-runc-v2 /usr/local/bin/docker /usr/local/bin/docker-init \
  /usr/local/bin/docker-proxy /usr/local/bin/dockerd /usr/local/bin/runc /usr/local/bin/
COPY --from=docker /usr/local/libexec/docker/cli-plugins/docker-buildx /usr/local/libexec/docker/cli-plugins/

# build-amazonlinux stands for the images of CodeBuild with Amazon Linux, whose
# build commands install packages with yum.
FROM docker.io/library/amazonlinux:2023@sha256:420626b3a88df1e5f87b9edb925aabe5ba35d1637b7ada340221f84895b61586 AS build-amazonlinux
RUN dnf -y install \
    ca-certificates findutils gcc-c++ git gzip iptables-nft jq make nodejs24 nodejs24-npm procps-ng python3 python3-pip shadow-utils sudo tar unzip wget which xz zip \
  && dnf clean all \
  && node --version
COPY --from=aws-cli /usr/local/aws-cli /usr/local/aws-cli
RUN ln -s /usr/local/aws-cli/v2/current/bin/aws /usr/local/bin/aws
COPY --from=docker \
  /usr/local/bin/containerd-shim-runc-v2 /usr/local/bin/docker /usr/local/bin/docker-init \
  /usr/local/bin/docker-proxy /usr/local/bin/dockerd /usr/local/bin/runc /usr/local/bin/
COPY --from=docker /usr/local/libexec/docker/cli-plugins/docker-buildx /usr/local/libexec/docker/cli-plugins/
