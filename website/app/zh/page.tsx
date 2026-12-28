import { localizedAlternates } from "../../lib/metadata";
import { guide } from "../../lib/source";
import { Home } from "../../components/home";

export const metadata = {
  title: { absolute: "AIBrix — Kubernetes 上的 LLM 推理控制面" },
  description: guide("zh").data.description,
  alternates: localizedAlternates("/zh/"),
};

export default function Page() {
  return <Home zh/>;
}
