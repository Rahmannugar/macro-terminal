import { APIError } from "./api";

export async function readExplanation(response: Response, preview: (text: string) => void) {
  if (!response.headers.get("content-type")?.includes("application/x-ndjson")) {
    return response.json();
  }
  const interrupted = new APIError(
    502,
    "incomplete_explanation",
    "Explanation interrupted. Try again.",
  );
  if (!response.body) throw interrupted;
  const reader = response.body.pipeThrough(new TextDecoderStream()).getReader();
  let buffer = "";
  let text = "";
  try {
    while (true) {
      const { value, done } = await reader.read();
      if (done) throw interrupted;
      buffer += value;
      let end = buffer.indexOf("\n");
      while (end >= 0) {
        const line = buffer.slice(0, end);
        buffer = buffer.slice(end + 1);
        const part = JSON.parse(line);
        if (part?.done === true && typeof part.text === "string" && part.text.trim()) {
          return { explanation: { text: part.text } };
        }
        if (typeof part?.delta !== "string") throw interrupted;
        text += part.delta;
        preview(text);
        end = buffer.indexOf("\n");
      }
    }
  } finally {
    await reader.cancel().catch(() => {});
  }
}
