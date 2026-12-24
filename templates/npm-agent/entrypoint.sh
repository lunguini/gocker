#!/bin/bash
# Writes the agent's config on the first start, then runs it. gocker puts
# preferences from the Mac into host-config files, and sets *_BASE_URL when it
# adds the API key outside the sandbox.
set -e

if command -v codex >/dev/null && [ ! -e ~/.codex/config.toml ]; then
    mkdir -p ~/.codex
    {
        cat ~/.codex/host-config.toml 2>/dev/null || true
        echo 'check_for_update_on_startup = false'
        # The built-in provider wants WebSockets, which gocker does not pass on.
        [ -z "$OPENAI_BASE_URL" ] || echo 'model_provider = "gocker"'
        printf '[projects.%s]\ntrust_level = "trusted"\n' "$(jq -n --arg d "$PWD" '$d')"
        [ -z "$OPENAI_BASE_URL" ] || cat <<TOML
[model_providers.gocker]
name = "OpenAI"
base_url = "$OPENAI_BASE_URL"
env_key = "OPENAI_API_KEY"
wire_api = "responses"
TOML
    } >~/.codex/config.toml
fi

if command -v gemini >/dev/null; then
    export GEMINI_CLI_TRUST_WORKSPACE=true
    if [ ! -e ~/.gemini/settings.json ]; then
        mkdir -p ~/.gemini
        auth='{}'
        [ -z "$GEMINI_API_KEY" ] || auth='{"security":{"auth":{"selectedType":"gemini-api-key"}}}'
        { cat ~/.gemini/host-settings.json 2>/dev/null || echo '{}'; } |
            jq --argjson auth "$auth" '. * $auth * {general: {enableAutoUpdate: false}}' >~/.gemini/settings.json
    fi
fi

exec "$@"
