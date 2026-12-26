# Design

This explains the parts that are easy to get wrong, why they are right, and what is left open. The names in `code` are where to look.

## One winner

A request becomes a `call`. It makes attempts, each in its own goroutine. An attempt reads the answer of its upstream into its own buffer, up to the first event that is part of the answer. Then it reports back and stops. `call.answer` takes the first attempt that got that far, cancels all others, and hands the winner to `relay`, the only function that writes an answer to the client.

It follows that

- a client never sees two answers mixed, because only one attempt ever reaches `relay`
- there is no retry after the first byte, because `answer` has returned by then
- a hedge cannot leak anything, because the loser's buffer is thrown away.

What counts as the first event matters. The Messages API opens with `message_start`, and an overloaded server can fail right after it. This event is therefore held back until a content block begins. An upstream that opens a stream and then fails costs the client some time and nothing else. The price is that the client's headers wait for the first token as well.

`TestNoClientSeesAMixture` sends 480 requests through three upstreams that answer with errors, hang, reset connections and cut streams after a random number of events. Every word of an answer names its attempt and position, so a mixture, a gap or a repetition would show.

**An error in the middle** is sent as an `error` event, or as a chunk with an `error` member. Both official SDKs turn these into exceptions. Closing the connection would do, too, but some clients would take the half answer for a whole one.

**A client that goes away** cancels the context of the attempt, which closes the connection to the provider.

**A slow client** blocks the write, and the same goroutine does the reading, so the upstream is slowed down by TCP. No queue grows in between. Since a slow client holds a place that others need, a write that takes more than 30 seconds ends the request.

**Flushing.** A piece goes out as soon as the reader has no complete event left in its buffer. One event at a time is sent at once, and a burst goes out together.

## Which attempt is next

`call.choose` takes the first model of the route that has not been tried and is ready. If there is none, it takes the one that is ready soonest, and waits up to ten seconds for it. If it takes longer, the client gets the error with a `retry-after`, because an SDK that waits by itself is better than a connection that hangs.

A model is not ready while

- it asked for a pause. `retry-after` holds for the model, so every request respects it
- a spending limit at the provider is reached. That does not go away in a minute, so it is asked only once a minute
- the breaker of its upstream is open.

The breaker counts results in a sliding window. It opens when enough of them are failures, and lets one request through after a pause that doubles each time [1]. A request that was cancelled says nothing about the upstream and does not count. An error like 400 or 429 counts as a success here: the server is alive. A rejected key is a failure, and the client learns that the key of Switchyard is wrong, not its own.

A request that a provider calls invalid is not tried elsewhere. It would most likely be invalid there, and the client should see the reason.

## Reading JSON that others read, too

Budgets depend on `max_tokens`. If Switchyard reads a body differently than the provider does, a client can say one number to the one and another to the other. Two differences are common in practice. If a name appears twice, some parsers take the first and some the last. And Go's older JSON package accepts `MAX_TOKENS` for `max_tokens`, which no provider does. `inspect` uses the newer package, which compares names exactly, and refuses bodies in which a name appears twice.

To pass a request on, its bytes are not parsed and written again. `Info.Rewrite` replaces the values it has to change at their positions in the text. Numbers keep their notation, and fields that did not exist when this was written arrive unharmed.

## Translation

Both codecs read into and write from the types in `chat`, which hold only what both APIs can say.

To notice what would get lost, `strict.Object` hands out members one by one, and `Rest` refuses what nobody took. A field that a provider adds next year is therefore refused by name, until somebody decides what it means. This is the opposite of the usual mapping, in which forgetting a field is silent.

Some differences took a decision:

- **Tool results.** One API has a message for each, the other wants all of them in the next user message, first. They are merged and split accordingly.
- **Tool calls in streams.** Messages sends one block after the other, and Chat Completions numbers its fragments, so it could mix them. Mixed fragments end the stream with an error. Holding back later calls until all earlier ones are certainly complete would delay every normal stream to serve one that has not been seen.
- **`finish_reason: "stop"` with tool calls** is what Chat Completions says when a tool was forced. It becomes `tool_use`.
- **A tool without arguments** streams nothing in one API and must be `{}` in the other.
- **Refusals** become `refusal` with an explanation on one side and `content_filter` with `message.refusal` on the other.
- **API versions.** Translated requests use the version `2023-06-01`, because `2026-10-21` refuses `temperature` for every model. Whether it is accepted is then up to the model.
- **Usage.** Chat Completions counts cached tokens as a part of the prompt, Messages beside it. Inside they do not overlap, as each kind has its own price. That tokens written to the cache are a part of `prompt_tokens`, too, is my reading of an example in the documentation, not a sentence in it.

The fuzz tests check two properties. A request that was translated can be read by the other side, and translating it back and forth changes nothing more. And whatever stream one side accepts comes out as a stream that the other side accepts. `TestStreamKeepsTheAnswer` cuts random answers into random pieces and compares what arrives with the answer translated in one piece.

## Budgets

**The invariant.** For each budget with a hard limit, in each window: `spent + reserved <= hard`. `Ledger.Reserve` checks all budgets of a request and adds to all of them under one lock, or to none. `Settle` replaces a reservation by a cost. If no cost is higher than its reservation, the sum cannot grow, and the invariant holds. This is escrow, as in bank accounts and in O'Neil's transactions [2].

`TestHardLimitHolds` runs 32 goroutines against four overlapping budgets while the configuration is swapped underneath, and keeps its own books. `TestBudgetHoldsOverHTTP` does the same through the whole gateway and adds up what the providers say they delivered.

**The bound.** So the question is whether a request can cost more than was reserved.

- *Input.* No token of a text is shorter than one byte, so the size of the body is an upper bound for its text. 1,024 tokens are added for what a provider puts around a prompt and its tools. An image counts with the configured `max_image_tokens`. Anything that refers to content of unknown size, such as a document or a file number, counts as the whole context of the model. The price is that of the most expensive kind of input, which is writing to the cache.
- *Output.* `max_tokens`, or the model's default from the configuration, which is then sent along. Reasoning is included in it in both APIs.
- *Everything else.* Tools that run at the provider can call the model several times, and web searches, priority processing and the like have prices of their own. Under a hard limit such requests are refused, unless the team has `allow_unpriced`. The check is a list of members that are known to be harmless, so a new feature is refused until it is looked at.
- *Attempts.* Every attempt reserves for itself. If a hedge or a retry does not fit into the budget, it does not happen.

If the bound fails anyway, because the prices, the size of the context or the tokens per image in the configuration are wrong, the ledger books the real cost. The limit is then passed by the sum of what the running requests cost too much, and by nothing else (`TestOvershootIsBounded`). `switchyard_reservation_exceeded_total` counts these cases, and it should stay at 0.

**When nobody says what it cost.** A provider that answers with an error status charges nothing, as far as the documentation goes, and one that was never reached neither. But a stream that is cut, or a request that ran into a timeout, has cost something, and the usage comes only at the end. Then every part that is known counts exactly, such as the prompt after `message_start`, and every other part with its bound. The dashboard shows how much of the money this is. With `"unknown_cost": "estimate"`, the output that was seen counts instead. This is closer to the truth on average, but tokens that were produced and never sent are missing, and the guarantee is gone.

**Money is an integer.** Amounts are nanodollars and prices picodollars per token. Each attempt is rounded up once.

**Windows** begin at midnight in the configured time zone. A request belongs to the window in which it was sent, however long it runs.

## A crash

Before an attempt is sent, a record with its reservation goes into the journal. When the request is over, a second record replaces it. After a crash, a first record without a second means that the money may have been spent, and the full reservation is booked. So the total can be too high after a crash, and never too low. `TestSpendingSurvivesACrashAtAnyByte` cuts the journal at every byte and compares, and `TestKill` does it with a real process and SIGKILL.

If the journal cannot be written, for example because the disk is full, new attempts are refused. Serving them would be spending money that a restart forgets.

## The journal

Records are framed with a length and a CRC-32C that also covers the position, so that old bytes in the wrong place do not look valid. After a crash the last frame may be incomplete, and is cut off.

What if a frame in the middle is broken? There are two very different reasons. A failed disk or a wrong hand destroyed what had been safe, and then the right thing is to stop and say so. Or the power failed, and a part of what had not been flushed yet is missing, which is normal, since the system writes pages in any order. To tell them apart, every frame says up to which position the file was known to be on disk when it was written. A hole in front of such a position is damage. Any other hole is the end of the journal. The danger of cutting without this distinction is described by Alagappan et al. [3].

Records are flushed once a second. A crash of the process loses nothing, as the system has the data. A power failure can lose the last second, including reservations. `TestCutAtEveryByte` and `TestDamageAtEveryByte` do what their names say.

After a flush fails, the journal refuses all further work. The system may have dropped the data already, and a second flush would report success without it [4].

## Fair queues

An upstream has a fixed number of places. When they are all taken, requests wait in one line per team. A free place goes to the waiting team with the lowest ratio of places to weight, and among equals to the one that has waited longest since its last turn. This is max-min fairness [5] on places, not on requests or tokens. A team with long answers holds its places longer and does not get more of them.

So a team that sends a thousand requests at once only makes its own line longer. A team that uses less than its share waits at most until one place becomes free (`TestGateIsFair`).

Rate limits are token buckets. Tokens of an answer are known only afterwards. The bucket is charged with an estimate, corrected at the end, and may go below zero. The debt has to be waited off, so the average is right, and a single answer can go over.

## Cache

The key is a hash of the body, byte by byte, with the API, its version and beta headers, and the route. Similar is not good enough, for the reason in the README. Rewriting numbers or sorting members would find a few more matches and could join two requests that a provider treats differently.

The first request for a key makes the call and the others wait for its complete answer. If it fails, or its client leaves, the next one in line takes over, one at a time. An answer is stored only if it was complete.

## Security

- Keys of apps are random and stored as SHA-256. A slow hash protects short passwords and is not needed for 256 random bits. The comparison takes constant time, and it also happens for names that do not exist.
- Keys of providers come from environment variables. They are sent only to the configured address: redirects are not followed, and `http` works only for the same machine, unless allowed. If a provider repeats a key in an error message, it is removed.
- From a client's headers, only the API version and beta headers go on.
- The dashboard loads nothing from other places, and a content security policy enforces it. Names and messages are inserted as text, never as HTML. The session cookie is not readable for scripts and not sent from other sites.
- Requests that a limit refuses are shown but not written to disk, so that a client in a loop cannot fill it.

## Not supported, on purpose

- **More than one instance.** The invariant of the budgets needs one place that decides. A shared database would do it, and add a round trip to every attempt and a second thing that can fail. Splitting each budget between instances would be the better way.
- **Continuing a broken stream at another provider.** The second model would have to go on in the middle of a sentence of the first. The result would look whole and be a mixture.
- **A cache for similar requests.**
- **Prompt changes**, such as compressing or adding text. What the app sends is what the model gets.

## Sources

No code was copied from other implementations. The ideas are from:

1. M. Nygard. Release It! Pragmatic Bookshelf, 2007. The circuit breaker.
2. P. O'Neil. The Escrow Transactional Method. ACM Transactions on Database Systems, 1986.
3. R. Alagappan et al. Protocol-Aware Recovery for Consensus-Based Storage. FAST 2018.
4. A. Rebello et al. Can Applications Recover from fsync Failures? USENIX ATC 2020.
5. A. Demers, S. Keshav, S. Shenker. Analysis and Simulation of a Fair Queueing Algorithm. SIGCOMM 1989. Fairness by weight, in the form that fits places instead of packets.
6. J. Dean, L. Barroso. The Tail at Scale. Communications of the ACM, 2013. Hedged requests.
7. The [Messages API](https://platform.claude.com/docs/en/api/messages) and the [Chat Completions API](https://developers.openai.com/api/reference/resources/chat/subresources/completions), and the type definitions in the official SDKs. The [HTML standard](https://html.spec.whatwg.org/multipage/server-sent-events.html) for event streams.

LiteLLM, Portkey, OpenRouter and Envoy AI Gateway came first with one API in front of many providers.
