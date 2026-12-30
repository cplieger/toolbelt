import { createInterface } from "node:readline";
import { Readable } from "node:stream";
import type { ReadableStream } from "node:stream/web";
import { afterEach, describe, expect, inject, it } from "vitest";

import { tools } from "@cplieger/ui/tools";
import type { News, Question, Send, Tools, ToolsOptions } from "@cplieger/ui/tools";

const prefix = `${inject("engine")}/tools`;

const send: Send = async ({ method, path, body, signal }) => {
  const res = await fetch(prefix + path, {
    method,
    signal,
    ...(body !== undefined && { body: JSON.stringify(body) }),
  });
  return { status: res.status, body: await res.json() };
};

/** How the page hears from the server: each callback, only that there was one, or nothing. */
type Way = "news" | "moved" | "none";

/** The server's callbacks, one a line. */
const listen = (way: Way) => (hear: (news: News) => void, signal: AbortSignal) => {
  void (async () => {
    const res = await fetch(`${inject("engine")}/news`, { signal });
    const lines = createInterface(Readable.fromWeb(res.body as ReadableStream));
    for await (const line of lines) {
      const news = JSON.parse(line) as News;
      hear(way === "moved" && news.kind !== "connected" ? { kind: "moved" } : news);
    }
  })().catch(() => undefined);
};

let end = new AbortController();
afterEach(() => {
  end.abort();
  end = new AbortController();
});

function begin(way: Way): { kept: Tools; questions: Question[]; notes: string[] } {
  const questions: Question[] = [];
  const notes: string[] = [];
  const options: ToolsOptions = {
    app: "testapp",
    send,
    confirm: (question) => {
      questions.push(question);
      return Promise.resolve(true);
    },
    notify: ({ text }) => {
      notes.push(text);
    },
    signal: end.signal,
    ...(way !== "none" && { on: listen(way) }),
  };
  return { kept: tools(options), questions, notes };
}

/** Waits until what the page would show is so. */
function until(kept: Tools, so: () => boolean): Promise<void> {
  return new Promise((resolve) => {
    const seen = new AbortController();
    const look = (): void => {
      if (so()) {
        seen.abort();
        resolve();
      }
    };
    kept.watch(look, seen.signal);
  });
}

async function entry(name: string, more: object = {}): Promise<void> {
  const install = `echo making ${name}; printf '#!/bin/sh\\necho 1\\n' > "$BIN/${name}"; chmod 755 "$BIN/${name}"`;
  const got = await send({
    method: "POST",
    path: "",
    body: { name, source: "manual", version: "1", install, ...more },
    signal: end.signal,
  });
  expect(got.status, JSON.stringify(got.body)).toBe(202);
}

const state = (kept: Tools, name: string): string | undefined =>
  kept.rows()?.find((row) => row.name === name)?.state.text;
const act = (kept: Tools, name: string, what: string) =>
  kept
    .rows()
    ?.find((row) => row.name === name)
    ?.acts.find((one) => one.name === what);

describe.each<[string, Way]>([
  ["with the server's news", "news"],
  ["told only that something moved", "moved"],
  ["without a stream", "none"],
])("%s", (_, way) => {
  const id = way;

  it("installs, and removes a tool with the one that needs it", async () => {
    const { kept, questions, notes } = begin(way);
    await entry(`base-${id}`);
    await entry(`top-${id}`, { requires: [`base-${id}`] });
    await until(kept, () => state(kept, `top-${id}`) === "Installed");
    await act(kept, `base-${id}`, "remove")?.run();
    await until(
      kept,
      () => state(kept, `base-${id}`) === undefined && state(kept, `top-${id}`) === undefined,
    );
    expect(questions).toEqual([
      expect.objectContaining({ text: `top-${id} needs it and will be removed too.` }),
    ]);
    expect(notes).toEqual([]);
  });

  it("shows a job's output while it runs, and stops it", async () => {
    const { kept } = begin(way);
    await entry(`slow-${id}`, { install: "echo begun; exec sleep 60" });
    await until(kept, () => kept.bar().work?.lines.includes("begun") === true);
    await kept.bar().work?.stop?.run();
    await until(kept, () => kept.bar().work?.live === false);
    expect(kept.bar().work?.headline).toBe(`Installing slow-${id}: cancelled`);
  });

  it("switches off and on, and waits for the install", async () => {
    const { kept } = begin(way);
    await entry(`one-${id}`);
    await until(kept, () => state(kept, `one-${id}`) === "Installed");
    await act(kept, `one-${id}`, "switch")?.run();
    await until(kept, () => state(kept, `one-${id}`) === "Switched off");
    const lines: string[] = [];
    await expect(
      kept.ensure(`one-${id}`, (all) => {
        lines.splice(0, lines.length, ...all);
      }),
    ).resolves.toEqual({ ok: true });
    await kept.refresh();
    expect(state(kept, `one-${id}`)).toBe("Installed");
    expect(lines).toContain(`making one-${id}`);
  });

  it("says why an install failed", async () => {
    const { kept } = begin(way);
    await entry(`bad-${id}`, { install: "echo no luck >&2; exit 3", disabled: true });
    const got = await kept.ensure(`bad-${id}`);
    expect(got).toMatchObject({ ok: false });
    await until(kept, () => state(kept, `bad-${id}`) === "Failed");
    expect(act(kept, `bad-${id}`, "install")?.label).toBe("Retry");
  });

  it("keeps the days a version waits", async () => {
    const { kept } = begin(way);
    await kept.refresh();
    const days = (kept.days() ?? 0) + 1;
    await expect(kept.saveDays(days)).resolves.toEqual({ saved: true });
    await expect(kept.saveDays(-1)).resolves.toMatchObject({ saved: false });
    await kept.refresh();
    expect(kept.days()).toBe(days);
  });
});

it("finds what cannot be installed here once asked to, with the reason", async () => {
  const { kept } = begin("none");
  let answered = (): void => undefined;
  const search = kept.search(() => {
    answered();
  }, end.signal);
  const after = (ask: () => void) =>
    new Promise<void>((resolve) => {
      answered = resolve;
      ask();
    });
  await after(() => {
    search.ask("zzgreet", true);
  });
  expect(search.found().hits).toEqual([]);
  await after(() => {
    search.withUnavailable(true);
  });
  expect(search.found().hits).toEqual([
    expect.objectContaining({ name: "zzgreet", not: "vfox:example/zzgreet" }),
  ]);
});
