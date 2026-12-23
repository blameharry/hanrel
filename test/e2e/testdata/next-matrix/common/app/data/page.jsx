import { unstable_cache } from "next/cache";

export const dynamic = "force-dynamic";

const fn = unstable_cache(async () => crypto.randomUUID(), ["fn"], { tags: ["data"] });

export default async function Page() {
  const res = await fetch(`http://127.0.0.1:${process.env.PORT}/api/random`, { cache: "force-cache", next: { tags: ["data"] } });
  return <main>{`fetch=${await res.text()};fn=${await fn()};`}</main>;
}
