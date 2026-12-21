"use client";

import { useState } from "react";
import useSWR from "swr";
import { Button } from "@/components/button";

const plans = { monthly: [0, 12, 49], yearly: [0, 120, 490] };

export function BillingToggle() {
  const [yearly, setYearly] = useState(false);
  // No network: SWR serves the fallback and never fetches.
  const { data: status } = useSWR("status", null, { fallbackData: "all systems normal" });
  const prices = yearly ? plans.yearly : plans.monthly;
  return (
    <div className="space-y-4">
      <Button intent="ghost" onClick={() => setYearly((y) => !y)}>
        {yearly ? "Show monthly" : "Show yearly"}
      </Button>
      <ul className="grid grid-cols-3 gap-4">
        {["Hobby", "Pro", "Team"].map((name, i) => (
          <li key={name} className="rounded-lg border p-4">
            <h3 className="font-semibold">{name}</h3>
            <p>${prices[i]}</p>
          </li>
        ))}
      </ul>
      <p className="text-xs text-neutral-500">Status: {status}</p>
    </div>
  );
}
