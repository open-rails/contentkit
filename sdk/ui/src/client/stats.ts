import type { MyStats } from "./generated/wire.js";
import type { Http } from "./http.js";
import { call } from "./route.js";

/** Signed-in reader statistics. */
export class StatsClient {
  constructor(private readonly http: Http) {}

  /** The signed-in reader's statistics: contents finished per kind, comments, reactions received and elapsed access per tier when billing supplies its history. */
  mine(signal?: AbortSignal): Promise<MyStats> {
    return call(this.http, "GET", "/me/stats", { signal });
  }
}
