import { cacheLife, cacheTag } from "next/cache";
import { connection } from "next/server";
import { Suspense } from "react";

async function local() {
  "use cache";
  cacheTag("local");
  cacheLife("max");
  return crypto.randomUUID();
}

async function remote(q) {
  "use cache: remote";
  cacheTag("remote");
  cacheLife("max");
  return `${q}-${crypto.randomUUID()}`;
}

async function Values() {
  await connection();
  return <p>{`local=${await local()};remote=${await remote("q")};live=${crypto.randomUUID()};`}</p>;
}

export default function Page() {
  return (
    <main>
      shell of release=one
      <Suspense fallback={<p>waiting</p>}>
        <Values />
      </Suspense>
    </main>
  );
}
