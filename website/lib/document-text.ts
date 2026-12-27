export function copyText(text: string) {
  const lines = text.split(/\r?\n/);
  const prompt = /^\s*\$ /;
  if (!lines.some(line => prompt.test(line))) return text.replace(/\r?\n$/, "");

  // Shell transcripts mix commands with output. Keep the blank lines between commands.
  const commands: string[] = [];
  let continuation = false;
  for (const line of lines) {
    if (!continuation && !prompt.test(line) && line.trim()) continue;
    commands.push(line.replace(prompt, ""));
    continuation = line.endsWith("\\");
  }
  return commands.join("\n").trimEnd();
}
