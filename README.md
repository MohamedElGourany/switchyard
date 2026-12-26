# Switchyard

One small program that stands between your apps and their AI providers. Your apps keep the SDK they have and change only the base URL. Switchyard adds failover, budgets that hold, rate limits, a cache, a key for each app, and a record of what every request cost.

It accepts the Anthropic Messages API and the OpenAI Chat Completions API and sends each request to a provider of either kind. It is written in Go with the standard library only, and needs no database.

![The dashboard: tracks from three teams to two providers, one of which is stopped, with spending, latency and rescued requests over time](docs/screen.png)

(The picture shows the demo. Its traffic, providers and prices are invented.)

## Try it

You need Go 1.27. You do not need a key of any provider.

```sh
git clone https://github.com/MohamedElGourany/switchyard
cd switchyard
go run ./cmd/switchyard demo
```

This starts two pretended providers and three teams that send them requests, and prints a link to the dashboard. After 15 seconds one provider breaks. The dashboard shows how its signal goes to red and the traffic moves to the other track:

```
  10s  fake-anthropic works      breaker closed       98 answered, 0 of them rescued, 3 by the cache, 0 over budget, 0 failed
  15s  fake-anthropic is broken  breaker closed      152 answered, 0 of them rescued, 7 by the cache, 0 over budget, 0 failed
  20s  fake-anthropic is broken  breaker closed      202 answered, 25 of them rescued, 12 by the cache, 0 over budget, 0 failed
  30s  fake-anthropic is broken  breaker half-open   311 answered, 94 of them rescued, 17 by the cache, 0 over budget, 0 failed
  40s  fake-anthropic works      breaker closed      420 answered, 163 of them rescued, 23 by the cache, 2 over budget, 0 failed
```

Click a request to see each attempt on a timeline.

## Use it

```sh
go build -o bin/switchyard ./cmd/switchyard
cp switchyard.example.json switchyard.json
bin/switchyard key -team search -name search-prod   # prints a key, and an entry for the file
```

Edit `switchyard.json`. Above all, **look up the prices**: those in the example are placeholders that nobody checked. Then:

```sh
export ANTHROPIC_API_KEY=... OPENAI_API_KEY=... SWITCHYARD_ADMIN_TOKEN=$(openssl rand -hex 24)
bin/switchyard check
bin/switchyard serve
```

And in the apps:

```python
client = anthropic.Anthropic(base_url="http://127.0.0.1:9500", api_key="sy_...")
client = openai.OpenAI(base_url="http://127.0.0.1:9500/v1", api_key="sy_...")
```

`model` is now the name of a route in the configuration. Either SDK can use any route.

`kill -HUP` loads a changed configuration without dropping a request. If the new file has a mistake, the old one stays in use.

## What it does

**Failover.** A route lists models in the order to try them. Errors, timeouts and streams that break before they say anything lead to the next attempt. A broken provider is left alone by a circuit breaker and tested with single requests. `retry-after` is respected for all requests, not only for the one that got it. Optionally a slow request gets a second one in parallel (`hedge_after`). Once the client has the first piece of an answer, there is no second attempt: the stream ends with an error that both SDKs raise as an exception.

**Budgets that hold.** Per team, key, model or any combination, per day or month, with a soft and a hard limit. Before each call the most it can cost is reserved, and afterwards the real cost takes its place. So a hundred parallel requests cannot pass the limit together. [How exactly, and what the limits of this are](DESIGN.md#budgets).

**Fairness.** Requests and tokens per minute and concurrent requests can be limited per team and key. When all places at a provider are taken, every team has its own queue, and the next place goes to the team that uses the fewest for its weight.

**Cache.** For teams that ask for it, a request that is byte for byte the same gets the same answer. It must say that a repeated answer is fine, with `temperature: 0` or, as newer models refuse that field, with the header `switchyard-cache: use`. If several clients ask the same at once, only one call is made. Teams never see each other's answers. There is no cache for *similar* requests. "Cancel my order 4711" and "cancel my order 4712" are very similar, and no threshold makes it safe to answer one with the other's answer.

**Records.** Every attempt is in an append-only journal with its times, tokens and cost. Prompts and answers are not stored, unless a team turns that on. Then what looks like a key, an address or a card number is removed first, by patterns that will miss some.

**Metrics** in the Prometheus format are at `/metrics`, for callers with the admin token.

## Translation

A request that goes to a provider of the same API is passed on with every byte it had, except for the model name, and `stream_options` and a token limit where they are needed for the bill. Unknown fields stay.

A request that goes to the other API is translated: system prompts, images, PDF files, tools and their results, structured output, effort, limits, stop reasons, usage, errors, and every event of a stream. **What cannot be translated is refused with an error that names the field.** Nothing is dropped in silence. If you can live without a field, say so per route, and Switchyard says in a header what it left out:

```json
"may_drop": ["cache_control", "thinking", "top_k"]
```

| Different on the other side | What happens |
| --- | --- |
| `seed`, `logprobs`, `n` above 1, `top_k`, JSON mode without a schema, audio, built-in tools, thinking budgets, ... | refused, or left out if the route allows it (`may_drop`) |
| a system message in the middle | passed on where the Messages API allows one, otherwise refused |
| `is_error` on a tool result | becomes the prefix `Error: `, noted in a header |
| `stop_sequences` through Chat Completions | work, but `stop_reason` says `end_turn`, noted in a header |
| reasoning text | is not passed on. Its tokens are counted |
| input tokens at the start of a stream | are 0 for Anthropic clients of an OpenAI provider, and correct at the end |

Answers carry `switchyard-model`, `switchyard-attempts`, `switchyard-request-id` and, where it applies, `switchyard-notes`, `switchyard-cache` and `switchyard-budget`.

## Has this been tested with real providers?

**No.** There was no API key where I built this. The translation follows the public documentation of both APIs, and the types in their SDKs, as of December 2026. It is tested with the official SDKs for Python and TypeScript, against pretended providers that I wrote and that check requests the way the documentation describes. A real provider may still behave differently. Try your own requests before you rely on it.

## How it works

```mermaid
flowchart LR
  A[App with its SDK] --> K[key and limits] --> C{cache} --> R[route]
  R --> T1[translate, queue, breaker, reserve] --> P1[provider 1]
  R -. next attempt .-> T2[translate, queue, breaker, reserve] --> P2[provider 2]
  P1 --> W[one winner] --> A
  P2 --> W
  W --> J[(journal)] --> D[dashboard]
```

| Where | What |
| --- | --- |
| [`internal/gateway`](internal/gateway) | [the calls](internal/gateway/call.go), [one attempt](internal/gateway/attempt.go), [the answer to the client](internal/gateway/handler.go) |
| [`internal/anthropic`](internal/anthropic), [`internal/openai`](internal/openai), [`internal/chat`](internal/chat) | the two APIs, and what they have in common |
| [`internal/sse`](internal/sse), [`internal/strict`](internal/strict), [`internal/inspect`](internal/inspect) | event streams, JSON without lost fields, and the most a request can cost |
| [`internal/budget`](internal/budget), [`internal/limit`](internal/limit), [`internal/cache`](internal/cache) | money, rates, queues, breakers, and answers |
| [`internal/journal`](internal/journal), [`internal/history`](internal/history) | records on disk and in memory |
| [`internal/admin`](internal/admin) | the dashboard |
| [`internal/fake`](internal/fake), [`sdk/`](sdk) | pretended providers, and the tests with the official SDKs |

[DESIGN.md](DESIGN.md) explains the hard parts, what can go wrong, and what follows from it.

## Numbers

`go run ./cmd/switchyard bench -clients 1,32`, on 2 virtual processors that other programs were using, too:

| Answer | Clients | Requests/s | First byte, median | First byte, 99% | Complete, median | Complete, 99% |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| in one piece, direct | 1 | 13974 | 0.05 ms | 0.34 ms | 0.05 ms | 0.34 ms |
| in one piece, through Switchyard | 1 | 5728 | 0.12 ms | 0.99 ms | 0.12 ms | 0.99 ms |
| streamed, direct | 1 | 1125 | 0.22 ms | 4.34 ms | 0.52 ms | 5.95 ms |
| streamed, through Switchyard | 1 | 585 | 0.72 ms | 8.50 ms | 0.85 ms | 9.81 ms |
| streamed, translated | 1 | 425 | 0.93 ms | 9.11 ms | 1.43 ms | 12.87 ms |
| in one piece, direct | 32 | 12286 | 1.20 ms | 18.48 ms | 1.20 ms | 18.48 ms |
| in one piece, through Switchyard | 32 | 4277 | 5.80 ms | 32.10 ms | 5.80 ms | 32.10 ms |
| streamed, direct | 32 | 1156 | 22.80 ms | 89.42 ms | 23.40 ms | 92.33 ms |
| streamed, through Switchyard | 32 | 611 | 46.47 ms | 134.18 ms | 47.63 ms | 139.04 ms |
| streamed, translated | 32 | 550 | 54.38 ms | 130.44 ms | 55.51 ms | 134.38 ms |

The pretended provider answers at once, with 100 words, each in an event of its own. So with one client, the proxy adds less than a tenth of a millisecond to a whole answer and about one to a translated stream. A real model takes hundreds of times longer.

What this does not show: client, proxy and provider share one process and its two processors, so with 32 clients they mostly wait for each other. There is no network, no TLS and no large prompt. The 99% columns say more about the busy machine than about the program.

## Use something else when

- you need many providers, or embeddings, images, audio and batches: [LiteLLM](https://github.com/BerriAI/litellm) supports more than a hundred
- you want guardrails, prompt management and a hosted control plane: [Portkey](https://github.com/Portkey-AI/gateway)
- you do not want to run anything, or want one bill for all models: [OpenRouter](https://openrouter.ai)
- you run Kubernetes and Envoy already: [Envoy AI Gateway](https://github.com/envoyproxy/ai-gateway)
- you use one of them already: [Kong](https://github.com/Kong/kong), [Cloudflare](https://developers.cloudflare.com/ai-gateway/) and [Vercel](https://vercel.com/ai-gateway) have gateways of their own

Switchyard is for a team that wants one program it can read, two APIs done carefully, and budgets with a proof.

## Limits

- It is one process. Budgets and limits live in its memory and in its journal, so two instances would each allow the full amount. There is no failover of Switchyard itself.
- Only Messages and Chat Completions, plus `count_tokens` and the list of models. No Responses API, no batches, no files, no embeddings. Bedrock and Vertex need other signatures and do not work.
- The reservation is a true upper bound and often ten times what a request costs in the end. Close to a hard limit, requests are refused that would have fitted. A prompt with a document counts as large as the model's context.
- Prices are flat per model. A provider that charges more above some prompt size, or by region, is not covered.
- An attempt that is cut off is booked with the most it can have cost, as nobody says what it did cost. `"unknown_cost": "estimate"` books a guess instead, and gives up the guarantee.
- A crash loses no money, only details. After a power failure, up to one second of records can be missing.
- The charts reach back as far as the last 200,000 requests. The journal keeps 90 days.
- The dashboard is for one administrator. There are no roles, and no TLS. Outside your machine, put a proxy in front that has it.
- Nothing slows down a client that guesses keys. They have 256 random bits.
- It has never run in production. I have only run it on Linux.

## Development

```sh
go vet ./... && go test -race ./...
go test ./internal/codec -fuzz FuzzRequest     # also FuzzStream, and FuzzReader and FuzzRewrite elsewhere
```

The tests with the SDKs need Python 3.13 and Node 22.18 or newer:

```sh
cd sdk/python && python3 -m venv .venv && .venv/bin/pip install -r requirements.txt && .venv/bin/pytest test_sdk.py
cd sdk/typescript && npm ci && npm test
```

MIT license. The dashboard contains the typeface [Barlow](https://github.com/jpt/barlow) under the [SIL Open Font License](internal/admin/web/barlow-LICENSE.txt).
