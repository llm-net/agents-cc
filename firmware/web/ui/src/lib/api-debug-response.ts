export interface DebugResponse {
  body: string;
  text: string;
  streamStatus?: "completed" | "failed" | "incomplete" | "interrupted";
}

function object(value: unknown): Record<string, unknown> {
  return value !== null && typeof value === "object" ? value as Record<string, unknown> : {};
}

function array(value: unknown): unknown[] { return Array.isArray(value) ? value : []; }

// Gemini candidates as returned by the Antigravity face; thought summaries are not answer text.
function geminiParts(value: unknown): unknown[] {
  const content = object(object(array(object(value).candidates)[0]).content);
  return array(content.parts).filter((part) => object(part).thought !== true);
}

function responseText(value: unknown, protocol: string): string {
  const json = object(value);
  const parts = protocol === "antigravity" ? geminiParts(json)
    : protocol === "openai_chat" ? array(json.choices).map((choice) => object(object(choice).message).content)
    : protocol === "anthropic_messages" ? array(json.content)
    : array(json.output).flatMap((item) => array(object(item).content));
  return parts.flatMap((part) => {
    const text = typeof part === "string" ? part : object(part).text ?? object(part).refusal;
    return typeof text === "string" ? [text] : [];
  }).join("\n");
}

function sseData(raw: string): string[] {
  return raw.replace(/\r\n?/g, "\n").split("\n\n")
    .map((frame) => frame.split("\n").filter((line) => line.startsWith("data:")).map((line) => line.slice(5).replace(/^ /, "")).join("\n"))
    .filter((data) => data && data !== "[DONE]");
}

// Each Gemini SSE frame is a GenerateContentResponse carrying a text delta; the
// final frame names a finishReason. STOP is the only normal completion.
function parseGeminiStream(raw: string): DebugResponse {
  let text = "";
  let streamStatus: DebugResponse["streamStatus"] = "interrupted";
  for (const data of sseData(raw)) {
    try {
      const event = object(JSON.parse(data));
      if (event.error !== undefined) { streamStatus = "failed"; continue; }
      text += responseText(event, "antigravity");
      const reason = object(array(event.candidates)[0]).finishReason;
      if (typeof reason === "string" && reason !== "") streamStatus = reason === "STOP" ? "completed" : "incomplete";
    } catch { /* Malformed frames remain visible in the full response. */ }
  }
  return { body: raw, text, streamStatus };
}

// Parsing stays in memory. Preserve the full wire response for inspection and
// distinguish a completed stream from a truncated or failed HTTP 200 response.
export function parseDebugResponse(raw: string, contentType: string, protocol: string): DebugResponse {
  if (!contentType.toLowerCase().includes("text/event-stream")) {
    try {
      const json: unknown = JSON.parse(raw);
      return { body: JSON.stringify(json, null, 2), text: responseText(json, protocol) };
    } catch { return { body: raw, text: "" }; }
  }
  if (protocol === "antigravity") return parseGeminiStream(raw);
  const parts = new Map<string, string>();
  let finalText: string | undefined;
  let streamStatus: DebugResponse["streamStatus"] = "interrupted";
  for (const data of sseData(raw)) {
    try {
      const event = object(JSON.parse(data));
      const key = `${event.output_index ?? 0}:${event.content_index ?? 0}`;
      if (event.type === "response.output_text.delta" && typeof event.delta === "string") {
        parts.set(key, (parts.get(key) ?? "") + event.delta);
      } else if (event.type === "response.output_text.done" && typeof event.text === "string") {
        parts.set(key, event.text);
      } else if (event.type === "response.completed" || event.type === "response.failed" || event.type === "response.incomplete") {
        streamStatus = event.type === "response.completed" ? "completed" : event.type === "response.failed" ? "failed" : "incomplete";
        if (Array.isArray(object(event.response).output)) finalText = responseText(event.response, "openai_responses");
      } else if (event.type === "error") {
        streamStatus = "failed";
      }
    } catch { /* Malformed frames remain visible in the full response. */ }
  }
  return { body: raw, text: finalText || [...parts.values()].join("\n"), streamStatus };
}
