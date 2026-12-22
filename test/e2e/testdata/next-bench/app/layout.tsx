import type { Metadata } from "next";
import localFont from "next/font/local";
import Link from "next/link";
import { Rocket } from "lucide-react";
import { pages } from "@/lib/utils";
import "./globals.css";

const inter = localFont({ src: "./fonts/inter-latin-400.woff2", variable: "--font-inter" });

export const metadata: Metadata = { title: "Bench", description: "hanrel warm deploy benchmark" };

export default function RootLayout({ children }: { children: React.ReactNode }) {
  return (
    <html lang="en" className={inter.variable}>
      <body className="font-sans">
        <header className="flex items-center gap-4 border-b p-4">
          <Rocket aria-hidden className="size-5" />
          <nav className="flex flex-wrap gap-3 text-sm">
            {pages.map((p) => (
              <Link key={p.href} href={p.href}>
                {p.title}
              </Link>
            ))}
          </nav>
        </header>
        <main className="mx-auto max-w-3xl p-8">{children}</main>
      </body>
    </html>
  );
}
