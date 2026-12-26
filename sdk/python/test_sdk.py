"""The official Python SDKs, pointed at Switchyard.

Every test runs against a provider that speaks the SDK's own API and against one that
speaks the other, and expects the same. The providers are pretended ones.
"""

from __future__ import annotations

import base64
import json
import subprocess
from collections.abc import Iterator
from pathlib import Path
from typing import Any

import anthropic
import openai
import pytest
from anthropic.types import MessageParam, ToolParam
from openai.types.chat import ChatCompletionFunctionToolParam, ChatCompletionMessageParam
from pydantic import BaseModel

ROOT = Path(__file__).resolve().parents[2]
ROUTES = ["anthropic", "openai"]
SCHEMA = {"type": "object", "properties": {"city": {"type": "string"}}, "required": ["city"], "additionalProperties": False}
PIXEL = base64.b64encode(b"not really a picture").decode()


class Place(BaseModel):
    city: str
    visitors: int


@pytest.fixture(scope="session")
def stage() -> Iterator[dict[str, str]]:
    process = subprocess.Popen(["go", "run", "./sdk/stage"], cwd=ROOT, stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True)
    assert process.stdout is not None and process.stdin is not None
    yield json.loads(process.stdout.readline())
    process.stdin.close()
    process.wait(timeout=20)


@pytest.fixture(scope="session")
def claude(stage: dict[str, str]) -> anthropic.Anthropic:
    return anthropic.Anthropic(base_url=stage["url"], api_key=stage["key"], max_retries=0)


@pytest.fixture(scope="session")
def oai(stage: dict[str, str]) -> openai.OpenAI:
    return openai.OpenAI(base_url=stage["url"] + "/v1", api_key=stage["key"], max_retries=0)


def words(text: str) -> int:
    """Counts the words of a pretended answer and checks that none is missing."""
    parts = text.split()
    assert [p.rsplit(".", 1)[1] for p in parts] == [str(i) for i in range(len(parts))]
    return len(parts)


@pytest.mark.parametrize("route", ROUTES)
class TestAnthropic:
    def test_create(self, claude: anthropic.Anthropic, route: str) -> None:
        message = claude.messages.create(model=route, max_tokens=50, system="be brief", messages=[{"role": "user", "content": "hello"}])
        assert message.content[0].type == "text" and words(message.content[0].text) == 12
        assert message.stop_reason == "end_turn" and message.usage.output_tokens == 12 and message.usage.input_tokens > 0
        assert message._request_id is not None and message._request_id.startswith("sy-")

    def test_max_tokens(self, claude: anthropic.Anthropic, route: str) -> None:
        message = claude.messages.create(model=route, max_tokens=3, messages=[{"role": "user", "content": "hello"}])
        assert message.stop_reason == "max_tokens" and message.usage.output_tokens == 3

    def test_stream(self, claude: anthropic.Anthropic, route: str) -> None:
        with claude.messages.stream(model=route, max_tokens=50, messages=[{"role": "user", "content": "hello"}]) as stream:
            text = "".join(stream.text_stream)
            message = stream.get_final_message()
        assert words(text) == 12
        assert message.stop_reason == "end_turn" and message.usage.output_tokens == 12 and message.usage.input_tokens > 0

    def test_tools(self, claude: anthropic.Anthropic, route: str) -> None:
        tools: list[ToolParam] = [{"name": "weather", "description": "Tells the weather", "input_schema": SCHEMA}]
        messages: list[MessageParam] = [{"role": "user", "content": "weather?"}]
        with claude.messages.stream(model=route, max_tokens=50, tools=tools, messages=messages) as stream:
            message = stream.get_final_message()
        assert message.stop_reason == "tool_use"
        call = message.content[-1]
        assert call.type == "tool_use" and call.name == "weather" and call.input == {"city": "Zürich"}
        # The answer goes back as the SDK gave it, which must be acceptable to both sides.
        messages += [
            {"role": "assistant", "content": message.content},
            {"role": "user", "content": [{"type": "tool_result", "tool_use_id": call.id, "content": "rain"}]},
        ]
        answer = claude.messages.create(model=route, max_tokens=50, tools=tools, messages=messages)
        assert answer.stop_reason == "end_turn"

    def test_structured_output(self, claude: anthropic.Anthropic, route: str) -> None:
        message = claude.messages.parse(model=route, max_tokens=50, output_format=Place, messages=[{"role": "user", "content": "x"}])
        assert message.parsed_output == Place(city="Zürich", visitors=7)

    def test_image(self, claude: anthropic.Anthropic, route: str) -> None:
        message = claude.messages.create(model=route, max_tokens=50, messages=[{"role": "user", "content": [
            {"type": "image", "source": {"type": "base64", "media_type": "image/png", "data": PIXEL}}, {"type": "text", "text": "what is it?"}]}])
        assert message.stop_reason == "end_turn"

    @pytest.mark.parametrize("trouble", ["break in the middle", "cut the line"])
    def test_error_in_a_stream(self, claude: anthropic.Anthropic, route: str, trouble: str) -> None:
        got = ""
        with pytest.raises(anthropic.APIError), claude.messages.stream(
            model=route, max_tokens=50, messages=[{"role": "user", "content": trouble}]) as stream:
            for text in stream.text_stream:
                got += text
        assert 0 < words(got) < 12


@pytest.mark.parametrize("route", ROUTES)
class TestOpenAI:
    def test_create(self, oai: openai.OpenAI, route: str) -> None:
        done = oai.chat.completions.create(model=route, max_completion_tokens=50, messages=[
            {"role": "developer", "content": "be brief"}, {"role": "user", "content": "hello"}])
        assert words(done.choices[0].message.content or "") == 12 and done.choices[0].finish_reason == "stop"
        assert done.usage is not None and done.usage.completion_tokens == 12
        assert done.usage.total_tokens == done.usage.prompt_tokens + 12
        assert done._request_id is not None and done._request_id.startswith("sy-")

    def test_stream(self, oai: openai.OpenAI, route: str) -> None:
        text, usage, finish = "", None, None
        for chunk in oai.chat.completions.create(model=route, stream=True, stream_options={"include_usage": True}, messages=[{"role": "user", "content": "hello"}]):
            usage = chunk.usage or usage
            for choice in chunk.choices:
                text += choice.delta.content or ""
                finish = choice.finish_reason or finish
        assert words(text) == 12 and finish == "stop" and usage is not None and usage.completion_tokens == 12

    def test_stream_without_usage(self, oai: openai.OpenAI, route: str) -> None:
        for chunk in oai.chat.completions.create(model=route, stream=True, messages=[{"role": "user", "content": "hello"}]):
            assert chunk.usage is None and len(chunk.choices) == 1

    def test_tools(self, oai: openai.OpenAI, route: str) -> None:
        tools: list[ChatCompletionFunctionToolParam] = [
            {"type": "function", "function": {"name": "weather", "description": "Tells the weather", "parameters": SCHEMA, "strict": True}}]
        messages: list[ChatCompletionMessageParam] = [{"role": "user", "content": "weather?"}]
        with oai.chat.completions.stream(model=route, tools=tools, messages=messages) as stream:
            message = stream.get_final_completion().choices[0].message
        assert message.tool_calls is not None
        call = message.tool_calls[0]
        assert call.function.name == "weather" and json.loads(call.function.arguments) == {"city": "Zürich"}
        sent: Any = message.model_dump(exclude_none=True, exclude={"parsed": True, "tool_calls": {"__all__": {"function": {"parsed_arguments"}, "index": True}}})
        messages += [sent, {"role": "tool", "tool_call_id": call.id, "content": "rain"}]
        done = oai.chat.completions.create(model=route, tools=tools, messages=messages)
        assert done.choices[0].finish_reason == "stop"

    def test_structured_output(self, oai: openai.OpenAI, route: str) -> None:
        done = oai.chat.completions.parse(model=route, response_format=Place, messages=[{"role": "user", "content": "x"}])
        assert done.choices[0].message.parsed == Place(city="Zürich", visitors=7)

    def test_image(self, oai: openai.OpenAI, route: str) -> None:
        done = oai.chat.completions.create(model=route, messages=[{"role": "user", "content": [
            {"type": "image_url", "image_url": {"url": "data:image/png;base64," + PIXEL}}, {"type": "text", "text": "what is it?"}]}])
        assert done.choices[0].finish_reason == "stop"

    @pytest.mark.parametrize("trouble", ["break in the middle", "cut the line"])
    def test_error_in_a_stream(self, oai: openai.OpenAI, route: str, trouble: str) -> None:
        got = ""
        with pytest.raises(openai.APIError):
            for chunk in oai.chat.completions.create(model=route, stream=True, messages=[{"role": "user", "content": trouble}]):
                got += chunk.choices[0].delta.content or ""
        assert 0 < words(got) < 12


def test_errors_have_the_right_type(claude: anthropic.Anthropic, oai: openai.OpenAI) -> None:
    with pytest.raises(anthropic.BadRequestError, match="top_k"):
        claude.messages.create(model="openai", max_tokens=5, messages=[{"role": "user", "content": "x"}], extra_body={"top_k": 5})
    with pytest.raises(openai.BadRequestError, match="seed"):
        oai.chat.completions.create(model="anthropic", seed=1, messages=[{"role": "user", "content": "x"}])
    with pytest.raises(anthropic.NotFoundError):
        claude.messages.create(model="nothing", max_tokens=5, messages=[{"role": "user", "content": "x"}])
    with pytest.raises(openai.AuthenticationError):
        oai.with_options(api_key="wrong").models.list()
    with pytest.raises(anthropic.RateLimitError) as limited:
        claude.messages.create(model="busy", max_tokens=5, messages=[{"role": "user", "content": "be busy"}])
    assert 25 <= int(limited.value.response.headers["retry-after"]) <= 30


def test_models(claude: anthropic.Anthropic, oai: openai.OpenAI) -> None:
    assert [m.id for m in claude.models.list()] == ["anthropic", "busy", "openai"]
    assert [m.id for m in oai.models.list()] == ["anthropic", "busy", "openai"]


def test_count_tokens(claude: anthropic.Anthropic) -> None:
    assert claude.messages.count_tokens(model="anthropic", messages=[{"role": "user", "content": "hello"}]).input_tokens > 0
