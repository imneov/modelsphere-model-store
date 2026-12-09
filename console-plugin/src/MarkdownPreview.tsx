import type { ReactNode } from "react";

interface MarkdownPreviewProps {
  markdown: string;
}

// Safe, zero-dependency Markdown renderer for ModelScope / HuggingFace README cards.
export function MarkdownPreview({ markdown }: MarkdownPreviewProps) {
  // Convert README HTML to Markdown text, never to DOM or trusted HTML.
  // Preserve fenced examples so HTML/code snippets remain readable as code.
  const normalized = markdown.replace(/\r\n?/g, "\n").replace(/^\uFEFF?---[ \t]*\n[\s\S]*?\n---[ \t]*(?:\n|$)/, "");
  const text = normalized.split(/(^[ \t]*```[^\n]*\n[\s\S]*?(?:^[ \t]*```[^\n]*(?:\n|$)|(?![\s\S]))|``[^\n]*?``|`[^`\n]*`)/m)
    .map((part, index) => {
      if (index % 2) return part;
      return part
        .replace(/<!--[\s\S]*?-->/g, "")
        .replace(/<(script|style)\b[^>]*>[\s\S]*?<\/\1\s*>/gi, "")
        .replace(/<h([1-3])\b[^>]*>([\s\S]*?)<\/h\1\s*>/gi, (_, level: string, content: string) => `\n${"#".repeat(Number(level))} ${content.trim()}\n`)
        .replace(/<a\b([^>]*)>([\s\S]*?)<\/a\s*>/gi, (_, attributes: string, label: string) => {
          const href = /\bhref\s*=\s*(?:"([^"]*)"|'([^']*)'|([^\s"'>]+))/i.exec(attributes);
          const url = href?.[1] ?? href?.[2] ?? href?.[3] ?? "";
          return /^https:\/\//i.test(url) ? `[${label}](${url})` : label;
        })
        .replace(/<(strong|b)\b[^>]*>([\s\S]*?)<\/\1\s*>/gi, "**$2**")
        .replace(/<code\b[^>]*>([\s\S]*?)<\/code\s*>/gi, "`$1`")
        .replace(/<br\b[^>]*>|<\/(?:p|div|li|tr)\s*>/gi, "\n")
        .replace(/<\/?[a-z][^>]*>/gi, "")
        .replace(/&(amp|lt|gt|quot|#39|nbsp);/g, (entity) => ({
          "&amp;": "&", "&lt;": "<", "&gt;": ">", "&quot;": '"', "&#39;": "'", "&nbsp;": " ",
        })[entity] ?? entity);
    }).join("");
  const lines = text.split("\n");
  const blocks: ReactNode[] = [];

  let i = 0;
  let key = 0;
  while (i < lines.length) {
    const line = lines[i];

    // Fenced code block
    if (line.trim().startsWith("```")) {
      const codeLines: string[] = [];
      i++;
      while (i < lines.length && !lines[i].trim().startsWith("```")) {
        codeLines.push(lines[i]);
        i++;
      }
      i++;
      blocks.push(
        <pre key={key++}>
          <code>{codeLines.join("\n")}</code>
        </pre>,
      );
      continue;
    }

    // Headings
    const heading = /^(#{1,3})\s+(.+)$/.exec(line.trim());
    if (heading) {
      const level = heading[1].length;
      const content = renderInline(heading[2]);
      if (level === 1) blocks.push(<h1 key={key++}>{content}</h1>);
      else if (level === 2) blocks.push(<h2 key={key++}>{content}</h2>);
      else blocks.push(<h3 key={key++}>{content}</h3>);
      i++;
      continue;
    }

    if (/^\s*(?:-{3,}|\*{3,}|_{3,})\s*$/.test(line)) {
      blocks.push(<hr key={key++} />);
      i++;
      continue;
    }

    if (/^\s*>/.test(line)) {
      const quote: string[] = [];
      while (i < lines.length && /^\s*>/.test(lines[i])) {
        quote.push(lines[i].replace(/^\s*>\s?/, ""));
        i++;
      }
      blocks.push(<blockquote key={key++}>{renderInline(quote.join(" "))}</blockquote>);
      continue;
    }

    if (line.includes("|") && i + 1 < lines.length && isTableDivider(lines[i + 1])) {
      const headers = tableCells(line);
      i += 2;
      const rows: string[][] = [];
      while (i < lines.length && lines[i].includes("|") && lines[i].trim()) {
        rows.push(tableCells(lines[i]));
        i++;
      }
      blocks.push(
        <div key={key++} className="mstore-readme-table">
          <table>
            <thead><tr>{headers.map((cell, index) => <th key={index}>{renderInline(cell)}</th>)}</tr></thead>
            <tbody>{rows.map((row, index) => <tr key={index}>{headers.map((_, column) => <td key={column}>{renderInline(row[column] ?? "")}</td>)}</tr>)}</tbody>
          </table>
        </div>,
      );
      continue;
    }

    // Unordered list
    if (/^\s*[-*•]\s+/.test(line)) {
      const items: ReactNode[] = [];
      while (i < lines.length && /^\s*[-*•]\s+/.test(lines[i])) {
        const text = lines[i].replace(/^\s*[-*•]\s+/, "");
        items.push(<li key={i}>{renderInline(text)}</li>);
        i++;
      }
      blocks.push(<ul key={key++}>{items}</ul>);
      continue;
    }

    if (line.trim() === "") {
      i++;
      continue;
    }

    // Paragraph (collect consecutive non-special lines)
    const para: string[] = [];
    while (
      i < lines.length &&
      lines[i].trim() !== "" &&
      !lines[i].trim().startsWith("```") &&
      !/^#{1,3}\s+/.test(lines[i].trim()) &&
      !/^\s*[-*•]\s+/.test(lines[i]) &&
      !/^\s*>/.test(lines[i]) &&
      !/^\s*(?:-{3,}|\*{3,}|_{3,})\s*$/.test(lines[i]) &&
      !(lines[i].includes("|") && i + 1 < lines.length && isTableDivider(lines[i + 1]))
    ) {
      para.push(lines[i].trim());
      i++;
    }
    blocks.push(<p key={key++}>{renderInline(para.join(" "))}</p>);
  }

  return <div className="mstore-readme mstore:text-sm mstore:text-foreground">{blocks}</div>;
}

function tableCells(line: string): string[] {
  return line.trim().replace(/^\|/, "").replace(/\|$/, "").split("|").map((cell) => cell.trim());
}

function isTableDivider(line: string): boolean {
  const cells = tableCells(line);
  return line.includes("|") && cells.length > 0 && cells.every((cell) => /^:?-{3,}:?$/.test(cell));
}

function renderInline(text: string): ReactNode[] {
  const nodes: ReactNode[] = [];
  const tokenRegex = /(`[^`]+`|\*\*[^*]+\*\*|\[([^\]]+)\]\((https?:\/\/[^)]+)\)|https?:\/\/[^\s)]+)/g;
  let lastIndex = 0;
  let match: RegExpExecArray | null;
  let idx = 0;

  while ((match = tokenRegex.exec(text)) !== null) {
    if (match.index > lastIndex) {
      nodes.push(text.slice(lastIndex, match.index));
    }
    const token = match[0];
    if (token.startsWith("`") && token.endsWith("`")) {
      nodes.push(<code key={idx++}>{token.slice(1, -1)}</code>);
    } else if (token.startsWith("**") && token.endsWith("**")) {
      nodes.push(<strong key={idx++}>{token.slice(2, -2)}</strong>);
    } else if (match[2] && match[3]) {
      nodes.push(
        <a
          key={idx++}
          href={match[3]}
          target="_blank"
          rel="noreferrer"
          className="mstore:text-primary mstore:underline-offset-2 mstore:hover:underline"
        >
          {renderInline(match[2])}
        </a>,
      );
    } else if (token.startsWith("http")) {
      nodes.push(
        <a
          key={idx++}
          href={token}
          target="_blank"
          rel="noreferrer"
          className="mstore:text-primary mstore:underline-offset-2 mstore:hover:underline"
        >
          {token}
        </a>,
      );
    }
    lastIndex = tokenRegex.lastIndex;
  }

  if (lastIndex < text.length) {
    nodes.push(text.slice(lastIndex));
  }
  return nodes;
}
