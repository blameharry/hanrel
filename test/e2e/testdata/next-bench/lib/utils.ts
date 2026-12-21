import { clsx, type ClassValue } from "clsx";
import { twMerge } from "tailwind-merge";

export function cn(...inputs: ClassValue[]) {
  return twMerge(clsx(inputs));
}

export const pages = [
  { href: "/", title: "Home" },
  { href: "/about", title: "About" },
  { href: "/features", title: "Features" },
  { href: "/pricing", title: "Pricing" },
  { href: "/blog", title: "Blog" },
  { href: "/changelog", title: "Changelog" },
  { href: "/docs", title: "Docs" },
  { href: "/careers", title: "Careers" },
  { href: "/contact", title: "Contact" },
  { href: "/faq", title: "FAQ" },
  { href: "/privacy", title: "Privacy" },
  { href: "/terms", title: "Terms" },
] as const;
