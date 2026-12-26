import { afterEach, describe, expect, it, vi } from "vitest";

import { ApiError, getDeliveryProblems, getDoctor, getOverview, getRepositoryAliases, listAgents, listThreads, readThread, revokeClaim, setConsoleCsrf, watchUi, type WatchFrame } from "./api";
import { server } from "./test/server";
import { http, HttpResponse } from "msw";

class FakeSocket {
  static latest: FakeSocket | null = null;
  static opened = 0;

  onopen: (() => void) | null = null;
  onmessage: ((event: { data: unknown }) => void) | null = null;
  onclose: (() => void) | null = null;

  constructor(readonly url: string) {
    FakeSocket.latest = this;
    FakeSocket.opened++;
  }

  close() {
    this.onclose?.();
  }
}

afterEach(() => {
  FakeSocket.latest = null;
  FakeSocket.opened = 0;
  setConsoleCsrf("");
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  vi.useRealTimers();
});

describe("thread acknowledgement", () => {
  it("posts the watermark as a path an older hub does not acknowledge", async () => {
    const fetch = vi.fn<typeof globalThis.fetch>(() => Promise.resolve(new Response(JSON.stringify({ read: 1 }), {
      status: 200,
      headers: { "Content-Type": "application/json" },
    })));
    vi.stubGlobal("fetch", fetch);
    await expect(readThread("ms_first", "rp_1", "ms_water", ["ms_first", "ms_water"])).resolves.toBe(1);
    expect(fetch).toHaveBeenCalledOnce();
    const [url, init] = fetch.mock.calls[0] ?? [];
    expect(String(url)).toContain("/v1/ui/threads/ms_first/read/ms_water");
    expect(JSON.parse(String(init?.body))).toEqual({ repository_id: "rp_1", last_message_id: "ms_water", message_ids: ["ms_first", "ms_water"] });
  });

  it("names a hundred shown messages at a time under the same watermark", async () => {
    const ids = Array.from({ length: 201 }, (_, index) => `ms_${index}`);
    const named: string[][] = [];
    server.use(http.post("*/v1/ui/threads/ms_0/read/ms_200", async ({ request }) => {
      const body = await request.json() as { message_ids: string[] };
      named.push(body.message_ids);
      return HttpResponse.json({ read: body.message_ids.length });
    }));
    await expect(readThread("ms_0", "", "ms_200", ids)).resolves.toBe(201);
    expect(named.map((part) => part.length)).toEqual([100, 100, 1]);
    expect(named.flat()).toEqual(ids);
  });

  it("does not post a read without a watermark", async () => {
    const fetch = vi.fn<typeof globalThis.fetch>();
    vi.stubGlobal("fetch", fetch);
    await expect(readThread("ms_first", "", "", ["ms_first"])).rejects.toMatchObject({ status: 400 });
    expect(fetch).not.toHaveBeenCalled();
  });
});

describe("thread search query", () => {
  it("requests one page with the current account and the exact search and sort filters", async () => {
    setConsoleCsrf("search-account-csrf");
    const query = { repository_id: "rp_iris", agent: "ag_claude", q: "retry & rollback?", sort: "relevance" as const, before: "long+cursor=", limit: 50 };
    const page = {
      threads: [{
        id: "ms_root",
        subject: "Rollout check",
        participants: ["claude-host", "human"],
        count: 2,
        last_at: "2026-11-06T10:05:00Z",
        unread: 0,
        match: {
          message_id: "ms_hit",
          sender: "claude-host",
          created_at: "2026-11-06T10:05:00Z",
          snippet: "Retry only after rollback.",
        },
      }],
      next: "relevance-cursor",
    };
    server.use(http.get("*/v1/ui/threads", ({ request }) => {
      expect(Object.fromEntries(new URL(request.url).searchParams)).toEqual({ ...query, limit: "50" });
      expect(request.headers.get("X-Iris-CSRF")).toBe("search-account-csrf");
      return HttpResponse.json(page);
    }));

    await expect(listThreads(query)).resolves.toEqual(page);
  });
});

describe("operator watch", () => {
  it("binds reads to the mounted session and requests a reset when the shared cookie changes", async () => {
    setConsoleCsrf("iris-first-csrf");
    const tokens: (string | null)[] = [];
    const unauthorized = vi.fn();
    window.addEventListener("iris:unauthorized", unauthorized);
    server.use(http.get("*/v1/ui/deliveries", ({ request }) => {
      tokens.push(request.headers.get("X-Iris-CSRF"));
      return new HttpResponse(null, { status: 401 });
    }));
    try {
      await expect(getDeliveryProblems()).rejects.toMatchObject({ status: 401 });
      expect(tokens).toEqual(["iris-first-csrf"]);
      expect(unauthorized).toHaveBeenCalledOnce();
    } finally {
      window.removeEventListener("iris:unauthorized", unauthorized);
    }
  });

  it.each(["fetch", "JSON", "read acknowledgement JSON"])("discards an old account's successful response after switching during %s", async (stage) => {
    setConsoleCsrf("iris-first-csrf");
    let finish!: () => void;
    const response = new Response(JSON.stringify({ threads: [], read: 1 }));
    const json = vi.fn(() => new Promise((resolve) => { finish = () => resolve({ threads: [], read: 1 }); }));
    if (stage !== "fetch") response.json = json;
    const fetch = vi.fn<typeof globalThis.fetch>(() => stage === "fetch"
      ? new Promise<Response>((resolve) => { finish = () => resolve(response); })
      : Promise.resolve(response));
    vi.stubGlobal("fetch", fetch);
    const pending = (stage === "read acknowledgement JSON" ? readThread("ms_first", "", "ms_first", ["ms_first"]) : listThreads({})).catch((error: unknown) => error);
    await vi.waitFor(() => expect(stage === "fetch" ? fetch : json).toHaveBeenCalledOnce());
    setConsoleCsrf("iris-second-csrf");
    finish();
    expect(await pending).toMatchObject({ name: "AbortError" });
    fetch.mockResolvedValueOnce(new Response(null, { status: 204 }));
    await revokeClaim(7);
    expect(fetch.mock.calls.at(-1)?.[1]?.headers).toMatchObject({ "X-Iris-CSRF": "iris-second-csrf" });
  });

  it("does not expire a new account when an old request fails after the browser switches sessions", async () => {
    setConsoleCsrf("iris-first-csrf");
    let finish!: () => void;
    const pending = new Promise<void>((resolve) => { finish = resolve; });
    const started = vi.fn();
    const unauthorized = vi.fn();
    window.addEventListener("iris:unauthorized", unauthorized);
    server.use(http.post("*/v1/ui/claims/:fence/revoke", async () => {
      started();
      await pending;
      return new HttpResponse(null, { status: 401 });
    }));
    const request = revokeClaim(7).catch((error: unknown) => error);
    await vi.waitFor(() => expect(started).toHaveBeenCalledOnce());
    setConsoleCsrf("iris-second-csrf");
    finish();
    expect(await request).toMatchObject({ status: 401 });
    expect(unauthorized).not.toHaveBeenCalled();
    window.removeEventListener("iris:unauthorized", unauthorized);
  });
  it("revalidates an established named session when revocation closes its socket", async () => {
    vi.useFakeTimers();
    vi.stubGlobal("WebSocket", FakeSocket);
    setConsoleCsrf("iris-current-csrf");
    const check = vi.fn().mockRejectedValue(new ApiError(401));
    const status = vi.fn();
    const stop = watchUi(() => {}, status, { check });
    const socket = FakeSocket.latest!;
    socket.onopen?.();
    socket.close();
    await vi.advanceTimersByTimeAsync(30_000);
    expect(check).toHaveBeenCalledOnce();
    expect(status).toHaveBeenLastCalledWith("unauthorized");
    expect(FakeSocket.latest).toBe(socket);
    stop();
  });

  it("adds memory-only CSRF to mutations and notifies the console after an authenticated 401", async () => {
    setConsoleCsrf("iris-current-csrf");
    const unauthorized = vi.fn();
    window.addEventListener("iris:unauthorized", unauthorized);
    server.use(http.post("*/v1/ui/claims/:fence/revoke", ({ request }) => {
      expect(request.headers.get("X-Iris-CSRF")).toBe("iris-current-csrf");
      return new HttpResponse(null, { status: 401 });
    }));
    await expect(revokeClaim(12)).rejects.toMatchObject({ status: 401 });
    expect(unauthorized).toHaveBeenCalledOnce();
    window.removeEventListener("iris:unauthorized", unauthorized);
  });
  it("refetches from a content-free frame and reconnects until stopped", async () => {
    vi.useFakeTimers();
    vi.stubGlobal("WebSocket", FakeSocket);
    const frames: WatchFrame[] = [];
    const statuses: string[] = [];
    const stop = watchUi(
      (frame) => frames.push(frame),
      (status) => statuses.push(status),
      { check: async () => undefined, random: () => 1 },
    );

    const socket = FakeSocket.latest;
    expect(socket?.url).toBe("ws://localhost:3000/v1/ui/watch");
    socket?.onopen?.();
    socket?.onmessage?.({ data: JSON.stringify({ cursor: 124, kind: "changed" }) });
    socket?.onmessage?.({ data: "{not json" });
    socket?.onmessage?.({ data: 12 });
    expect(frames).toEqual([{ cursor: 124, kind: "changed" }]);
    expect(statuses).toEqual(["connecting", "live"]);

    socket?.close();
    await vi.advanceTimersByTimeAsync(1000);
    expect(statuses).toContain("reconnecting");
    expect(FakeSocket.latest).not.toBe(socket);

    stop();
    FakeSocket.latest?.close();
    const count = statuses.length;
    vi.advanceTimersByTime(5000);
    expect(statuses).toHaveLength(count);
  });

  // A socket that keeps failing is retried ever more slowly, up to 30 s, and an open resets it.
  it("backs off from a second up to thirty with jitter and starts over after an open", async () => {
    vi.useFakeTimers();
    vi.stubGlobal("WebSocket", FakeSocket);
    let checks = 0;
    const statuses: string[] = [];
    const stop = watchUi(() => undefined, (status) => statuses.push(status), {
      check: async () => {
        checks++;
      },
      random: () => 1,
    });
    const reconnectsAfter = async (ms: number) => {
      const socket = FakeSocket.latest;
      socket?.close();
      await vi.advanceTimersByTimeAsync(ms - 1);
      expect(FakeSocket.latest).toBe(socket);
      await vi.advanceTimersByTimeAsync(1);
      expect(FakeSocket.latest).not.toBe(socket);
    };
    for (const ms of [1000, 2000, 4000, 8000, 16000, 30000, 30000]) {
      await reconnectsAfter(ms);
    }
    expect(checks).toBe(7);
    FakeSocket.latest?.onopen?.();
    await reconnectsAfter(1000);
    expect(checks).toBe(8);
    expect(statuses.filter((status) => status === "reconnecting")).toHaveLength(8);
    stop();
  });

  it("waits at least half a step when the jitter is smallest", async () => {
    vi.useFakeTimers();
    vi.stubGlobal("WebSocket", FakeSocket);
    const stop = watchUi(() => undefined, undefined, { check: async () => undefined, random: () => 0 });
    const socket = FakeSocket.latest;
    socket?.close();
    await vi.advanceTimersByTimeAsync(499);
    expect(FakeSocket.latest).toBe(socket);
    await vi.advanceTimersByTimeAsync(1);
    expect(FakeSocket.latest).not.toBe(socket);
    stop();
  });

  // A browser never sees a handshake's 401, so a socket that never opened asks over HTTP. A
  // refused session ends the watch instead of knocking every second for ever.
  it("stops and says unauthorized when the session is refused, and retries when the hub is only down", async () => {
    vi.useFakeTimers();
    vi.stubGlobal("WebSocket", FakeSocket);
    const statuses: string[] = [];
    let answer: unknown = new TypeError("Failed to fetch");
    const stop = watchUi(() => undefined, (status) => statuses.push(status), {
      check: () => Promise.reject(answer),
      random: () => 1,
    });
    let socket = FakeSocket.latest;
    socket?.close();
    await vi.advanceTimersByTimeAsync(1000);
    expect(FakeSocket.latest).not.toBe(socket);

    answer = new ApiError(500);
    socket = FakeSocket.latest;
    socket?.close();
    await vi.advanceTimersByTimeAsync(2000);
    expect(FakeSocket.latest).not.toBe(socket);

    answer = new ApiError(401);
    socket = FakeSocket.latest;
    socket?.close();
    await vi.advanceTimersByTimeAsync(60000);
    expect(FakeSocket.latest).toBe(socket);
    expect(statuses.at(-1)).toBe("unauthorized");
    stop();
  });

  it("does nothing after stop, even when a check answers later", async () => {
    vi.useFakeTimers();
    vi.stubGlobal("WebSocket", FakeSocket);
    const statuses: string[] = [];
    const answers: { resolve: () => void; reject: (error: unknown) => void }[] = [];
    const stop = watchUi(() => undefined, (status) => statuses.push(status), {
      check: () => new Promise<void>((resolve, reject) => answers.push({ resolve, reject })),
    });
    FakeSocket.latest?.close();
    FakeSocket.latest?.close();
    expect(answers).toHaveLength(2);
    const socket = FakeSocket.latest;
    stop();
    answers[0]?.resolve();
    answers[1]?.reject(new ApiError(401));
    await vi.advanceTimersByTimeAsync(60000);
    expect(FakeSocket.latest).toBe(socket);
    expect(statuses).toEqual(["connecting"]);
  });

  it("opens a secure socket from an https page and omits an empty thread query", async () => {
    vi.stubGlobal("WebSocket", FakeSocket);
    for (const [page, socket] of [
      ["https://console.example/iris", "wss://console.example/v1/ui/watch"],
      ["http://localhost:3000/iris", "ws://localhost:3000/v1/ui/watch"],
    ]) {
      vi.stubGlobal("location", new URL(page as string));
      const stop = watchUi(() => undefined);
      expect(FakeSocket.latest?.url).toBe(socket);
      stop();
    }
    vi.unstubAllGlobals();

    let search = "unset";
    server.use(
      http.get("*/v1/ui/threads", ({ request }) => {
        const url = new URL(request.url);
        if (url.pathname !== "/v1/ui/threads" || url.search !== "") {
          return undefined;
        }
        search = url.search;
        return HttpResponse.json({ threads: [] });
      }),
    );
    await expect(listThreads({})).resolves.toEqual({ threads: [] });
    expect(search).toBe("");
  });

  it("revokes by fence and treats a missing doctor report as absent", async () => {
    let fence = "";
    server.use(
      http.post("*/v1/ui/claims/:fence/revoke", ({ params }) => {
        fence = String(params.fence);
        return new HttpResponse(null, { status: 204 });
      }),
      http.get("*/v1/ui/doctor", () => new HttpResponse(null, { status: 404 })),
    );

    await revokeClaim(12);
    await expect(getDoctor()).resolves.toBeNull();
    expect(fence).toBe("12");
  });
});

describe("delivery problems", () => {
  it("asks for one repository's view, or the whole hub's", async () => {
    const seen: string[] = [];
    const body = { messages: [], more: false, window_s: 604800, wait_s: 900 };
    server.use(
      http.get("*/v1/ui/deliveries", ({ request }) => {
        seen.push(new URL(request.url).search);
        return HttpResponse.json(body);
      }),
    );
    await expect(getDeliveryProblems("rp a")).resolves.toEqual(body);
    await expect(getDeliveryProblems()).resolves.toEqual(body);
    expect(seen).toEqual(["?repository_id=rp%20a", ""]);
  });
});

describe("compact overview, agents and repository aliases", () => {
  it("requests full or compact overview and uses compact overview for default watch checks", async () => {
    vi.stubGlobal("WebSocket", FakeSocket);
    const searches: string[] = [];
    server.use(
      http.get("*/v1/ui/overview", ({ request }) => {
        searches.push(new URL(request.url).search);
        return HttpResponse.json({ repositories: [], agents: [], claims: [], human_unread: 0 });
      }),
    );

    await getOverview();
    await getOverview({ compact: true });
    const stop = watchUi(() => undefined);
    FakeSocket.latest?.close();
    await vi.waitFor(() => expect(searches).toEqual(["", "?compact=1", "?compact=1"]));
    stop();
  });

  it("serializes agent list filters and fetches repository aliases by encoded ID", async () => {
    const queries: Record<string, string>[] = [];
    server.use(
      http.get("*/v1/ui/agents", ({ request }) => {
        queries.push(Object.fromEntries(new URL(request.url).searchParams));
        return HttpResponse.json({ as_of: "2026-12-26T00:00:00Z", agents: [], next: "cur_1" });
      }),
      http.get("*/v1/ui/repositories/:id/aliases", ({ params }) => {
        expect(params.id).toBe("rp/a b");
        return HttpResponse.json({ repository_id: "rp/a b", aliases: ["remote:github.com/o/r"] });
      }),
    );

    await expect(listAgents()).resolves.toEqual({ as_of: "2026-12-26T00:00:00Z", agents: [], next: "cur_1" });
    await expect(listAgents({ repository_id: "rp_1", name_prefix: "codex-", state: "inactive", before: "c1", limit: 100 }))
      .resolves.toEqual({ as_of: "2026-12-26T00:00:00Z", agents: [], next: "cur_1" });
    expect(queries).toEqual([
      {},
      { repository_id: "rp_1", name_prefix: "codex-", state: "inactive", before: "c1", limit: "100" },
    ]);
    await expect(getRepositoryAliases("rp/a b")).resolves.toEqual(["remote:github.com/o/r"]);
  });
});

describe("watch visibility gating", () => {
  it("defers reconnect checks and sockets on a hidden startup until visible", async () => {
    vi.useFakeTimers();
    vi.stubGlobal("WebSocket", FakeSocket);
    let state: DocumentVisibilityState = "hidden";
    vi.spyOn(document, "visibilityState", "get").mockImplementation(() => state);
    const check = vi.fn().mockResolvedValue(undefined);
    const stop = watchUi(() => undefined, undefined, { check, random: () => 0 });
    expect(FakeSocket.opened).toBe(1);

    FakeSocket.latest?.close();
    await vi.advanceTimersByTimeAsync(60_000);
    expect(check).not.toHaveBeenCalled();
    expect(FakeSocket.opened).toBe(1);

    state = "visible";
    document.dispatchEvent(new Event("visibilitychange"));
    await vi.advanceTimersByTimeAsync(500);
    expect(check).toHaveBeenCalledOnce();
    expect(FakeSocket.opened).toBe(2);
    stop();
  });

  it("defers a pending retry timer that matures after hiding and makes no requests after stop", async () => {
    vi.useFakeTimers();
    vi.stubGlobal("WebSocket", FakeSocket);
    let state: DocumentVisibilityState = "visible";
    vi.spyOn(document, "visibilityState", "get").mockImplementation(() => state);
    const check = vi.fn().mockResolvedValue(undefined);
    const stop = watchUi(() => undefined, undefined, { check, random: () => 1 });

    FakeSocket.latest?.close();
    await Promise.resolve();
    expect(check).toHaveBeenCalledOnce();

    state = "hidden";
    document.dispatchEvent(new Event("visibilitychange"));
    await vi.advanceTimersByTimeAsync(60_000);
    expect(FakeSocket.opened).toBe(1);

    stop();
    state = "visible";
    document.dispatchEvent(new Event("visibilitychange"));
    await vi.advanceTimersByTimeAsync(60_000);
    expect(check).toHaveBeenCalledOnce();
    expect(FakeSocket.opened).toBe(1);
  });
});
