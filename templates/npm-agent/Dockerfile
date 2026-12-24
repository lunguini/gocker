# Sandbox image for coding agents that are published on npm.
#   docker build --build-arg PACKAGE=@openai/codex templates/npm-agent
FROM node:22-bookworm-slim

RUN apt-get update && apt-get install -y --no-install-recommends \
    bash ca-certificates curl fd-find git jq less make openssh-client python3 ripgrep \
    && rm -rf /var/lib/apt/lists/* \
    && ln -s "$(which fdfind)" /usr/local/bin/fd \
    && userdel -r node \
    && useradd -m -s /bin/bash -u 1000 sandbox \
    && mkdir -p /workspace && chown sandbox:sandbox /workspace

# In the user's home, so that the agent can update itself.
USER sandbox
ENV HOME=/home/sandbox NPM_CONFIG_PREFIX=/home/sandbox/.npm-global PATH="/home/sandbox/.npm-global/bin:${PATH}"
ARG PACKAGE
RUN npm install -g "$PACKAGE" && npm cache clean --force

COPY entrypoint.sh /usr/local/bin/entrypoint.sh
WORKDIR /workspace
ENTRYPOINT ["bash", "/usr/local/bin/entrypoint.sh"]
CMD ["bash"]
