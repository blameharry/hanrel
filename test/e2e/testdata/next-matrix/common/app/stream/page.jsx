import { Suspense } from "react";

export const dynamic = "force-dynamic";

async function Slow() {
  await new Promise((r) => setTimeout(r, 2000));
  return <p>slow part</p>;
}

export default function Page() {
  return (
    <main>
      <p>fast part</p>
      <Suspense fallback={<p>waiting</p>}>
        <Slow />
      </Suspense>
    </main>
  );
}
