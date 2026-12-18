# Language models

- [Other providers](#other-providers)
- [No model](#no-model)

The bot uses [OpenRouter](https://openrouter.ai) by default: set `MODEL_API_KEY` to your OpenRouter key and `MODEL` to the model's `provider/model` name.

## Other providers

The bot speaks OpenAI's chat completions format, which most providers and local servers offer: OpenAI, Ollama, LM Studio, vLLM, llama.cpp, Groq, Together, Mistral, DeepSeek, and the compatible endpoints of Gemini and Anthropic. Set `MODEL_API_URL` to the API's base URL (the part before `/chat/completions`), `MODEL` to the model's name there, and `MODEL_API_KEY` if it needs one. For example, a local [Ollama](https://ollama.com), which needs no key:

```
MODEL_API_URL=http://localhost:11434/v1
MODEL=qwen3
MODEL_REASONING=none
```

What differs from OpenRouter:

- OpenRouter's extras are sent only to OpenRouter: the request not to use providers that collect data, and the request for the cost. Read your provider's own data policy.
- `MODEL_REASONING` goes as the standard `reasoning_effort`. Some APIs reject it for a model that doesn't reason; set `none` to leave it out. An addon's sampling request that asks for no reasoning still gets this setting here, since leaving it out would give the model's own default, which may be more; only on OpenRouter is reasoning turned off for it.
- Only OpenRouter's model list says what a model supports, so elsewhere the bot assumes the model takes images and can call tools, as the startup log says. If the API rejects a request with images (a 400 or 422), the bot logs a warning, answers that message without them (the model is told it can't see them) and sends no more images until it restarts; the same goes for tools, and chat commands then answer that they need tools. Usually only that first rejected request is wasted; when a message carried both and the tools were the problem, two are, and images stay on.
- OpenRouter's web search runs only on OpenRouter; elsewhere it is left out, with a warning at startup.
- An `https://` API must offer TLS 1.3. A local one can be plain `http://`.
- Under Docker, `compose.yaml`'s `network_mode: host` shares the host's network, so `MODEL_API_URL=http://localhost:11434/v1` reaches a server on the host. With the [Unix socket](SOCKET.md) setup the container has its own network instead, and `localhost` is the container itself: reach a server on the host with `extra_hosts: ["host.docker.internal:host-gateway"]` in `compose.yaml` and `MODEL_API_URL=http://host.docker.internal:11434/v1`, with the server listening on the Docker bridge address as well as 127.0.0.1 (for Ollama, `OLLAMA_HOST=172.17.0.1:11434`, which the host and its containers can both reach), or with its port firewalled. Ollama has no authentication, so `OLLAMA_HOST=0.0.0.0` lets anyone who can reach the port use it (PRIVACY RISK).

## No model

With neither `MODEL_API_KEY` nor `MODEL_API_URL` set, the bot runs without a model, and its startup log warns "no model: set MODEL_API_KEY (or MODEL_API_URL for a provider that needs no key); until then only commands are answered". Commands still work: `/intro`, `/schedule` and its aliases, and scheduled plain text is posted as written; `/intro` then says it runs no model. Anything else addressed to it, a mention, a reply or a DM, gets no reply, no typing indicator and no model request. Nothing is kept in history, not even group context. Of the MCP servers, only [addons](FILES_LINKS_TOOLS_MCP.md#addons) are started, and none is offered the model.

---

[Back to README.md](../README.md)
