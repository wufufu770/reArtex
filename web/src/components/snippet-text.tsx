"use client";

import * as React from "react";

// BodyMatchSnippets wraps the literal hit with \x01 / \x02 control markers so the
// backend can point at WHERE a search matched without shipping HTML. Scan the
// markers directly and render React text nodes + <mark> — never HTML injection.
const OPEN = String.fromCharCode(1);
const CLOSE = String.fromCharCode(2);

export function SnippetText({ snippet, className }: { snippet: string; className?: string }) {
  const parts: React.ReactNode[] = [];
  let cursor = 0;
  let key = 0;
  for (;;) {
    const start = snippet.indexOf(OPEN, cursor);
    if (start < 0) break;
    const end = snippet.indexOf(CLOSE, start + 1);
    if (end < 0) break;
    if (start > cursor) {
      parts.push(<React.Fragment key={`t${key++}`}>{snippet.slice(cursor, start)}</React.Fragment>);
    }
    parts.push(
      <mark key={`m${key++}`} className="rounded-[2px] bg-yellow-300 px-0.5 font-medium text-black">
        {snippet.slice(start + 1, end)}
      </mark>,
    );
    cursor = end + 1;
  }
  if (cursor < snippet.length) {
    parts.push(<React.Fragment key={`e${key}`}>{snippet.slice(cursor)}</React.Fragment>);
  }
  return <span className={className}>{parts}</span>;
}
