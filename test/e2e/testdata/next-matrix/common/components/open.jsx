"use client";
import dynamic from "next/dynamic";
import { useState } from "react";

// A chunk the browser asks for only on a click, maybe long after a deploy.
const Late = dynamic(() => import("./late"), { ssr: false });

export default function Open() {
  const [open, setOpen] = useState(false);
  return <button onClick={() => setOpen(true)}>{open ? <Late /> : "open"}</button>;
}
