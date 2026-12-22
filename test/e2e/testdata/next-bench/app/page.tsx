import Link from "next/link";
import { ArrowRight } from "lucide-react";
import { Button } from "@/components/button";

export default function Home() {
  return (
    <section className="space-y-6">
      <h1 className="text-4xl font-bold">Ship faster</h1>
      <p id="marker">marker=cold</p>
      <p id="env">env={process.env.NEXT_PUBLIC_MARKER ?? "unset"}</p>
      <Link href="/pricing">
        <Button>
          See pricing <ArrowRight aria-hidden className="size-4" />
        </Button>
      </Link>
    </section>
  );
}
