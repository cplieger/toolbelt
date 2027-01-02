/**
 * Go's answers fit what the page of tools reads, and each field that it does not read has its
 * reason here. A field that Go gains, loses or changes stops the typecheck until somebody decides.
 */

import type {
  Inventory,
  Job,
  Jobs,
  Limit,
  ListInfo,
  OwnTool,
  SearchAnswer,
  SearchHit,
  ToolInfo,
} from "@cplieger/ui/tools";
import { expect, expectTypeOf, it } from "vitest";

import type * as Go from "./wire/types.gen.js";

/** Go's fields that the page does not read. */
type Left<From, To> = Record<Exclude<keyof From, keyof To>, string>;
/** The page's fields that Go does not send. */
type Lost<From, To> = Exclude<keyof To, keyof From>;
type Image = Inventory["system"][number];
type Package = Inventory["apt_packages"][number];

const LEFT = {
  tool: {
    updated_at: "the state and its error say what changed",
    incomplete_version: "the job's output and the log say it, and the page has no line for it yet",
  } satisfies Left<Go.ToolInfo, ToolInfo>,
  own: {} satisfies Left<Go.OwnToolInfo, OwnTool>,
  job: {
    error_code: "the rate limit and the error say it",
    cancel_cause: "that it was cancelled is enough",
    created_at: "nobody asked for the times yet",
    started_at: "the same",
    ended_at: "the same",
  } satisfies Left<Go.Job, Job>,
  limit: {} satisfies Left<Go.ForgeRateLimit, Limit>,
  list: {
    commits: "the tag in refs says it",
    unavailable: "the search shows them one by one",
    skipped: "a tool this engine is too old for is among them, with that reason",
  } satisfies Left<Go.CatalogInfo, ListInfo>,
  hit: {
    match: "the server's order has it already",
    featured: "the empty search shows the featured ones",
    apt: "the source says it",
  } satisfies Left<Go.SearchHit, SearchHit>,
  found: {} satisfies Left<Go.SearchResponse, SearchAnswer>,
  inventory: {
    job: "GET /jobs has it, with the ones that wait",
  } satisfies Left<Go.Inventory, Inventory>,
  image: {} satisfies Left<Go.SystemTool, Image>,
  package: {} satisfies Left<Go.AptPackage, Package>,
  jobs: {} satisfies Left<Go.JobsResponse, Jobs>,
};

it("sends what the page reads", () => {
  expectTypeOf<Go.ToolInfo>().toExtend<ToolInfo>();
  expectTypeOf<Go.OwnToolInfo>().toExtend<OwnTool>();
  expectTypeOf<Go.Job>().toExtend<Job>();
  expectTypeOf<Go.ForgeRateLimit>().toExtend<Limit>();
  expectTypeOf<Go.CatalogInfo & Required<Pick<Go.CatalogInfo, "refs">>>().toExtend<ListInfo>();
  expectTypeOf<Go.SearchHit>().toExtend<SearchHit>();
  expectTypeOf<Go.SearchResponse>().toExtend<SearchAnswer>();
  expectTypeOf<
    Go.Inventory & Required<Pick<Go.Inventory, "own" | "apt_packages">>
  >().toExtend<Inventory>();
  expectTypeOf<
    NonNullable<
      | Go.JobsResponse["active"]
      | Go.JobsResponse["waiting"][number]
      | Go.JobsResponse["recent"][number]
    >
  >().toExtend<Job>();
  expectTypeOf<Go.Settings>().toEqualTypeOf<{ min_release_age_days: number }>();
  expectTypeOf<
    | Lost<Go.ToolInfo, ToolInfo>
    | Lost<Go.OwnToolInfo, OwnTool>
    | Lost<Go.Job, Job>
    | Lost<Go.ForgeRateLimit, Limit>
    | Lost<Go.CatalogInfo, ListInfo>
    | Lost<Go.SearchHit, SearchHit>
    | Lost<Go.SearchResponse, SearchAnswer>
    | Lost<Go.Inventory, Inventory>
    | Lost<Go.SystemTool, Image>
    | Lost<Go.AptPackage, Package>
    | Lost<Go.JobsResponse, Jobs>
  >().toBeNever();
  const reasons = Object.values(LEFT).flatMap((left) => Object.values<string>(left));
  expect(reasons).not.toContain("");
});
