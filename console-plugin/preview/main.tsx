import { createRoot } from "react-dom/client";
import { FolderKanban, Hexagon } from "lucide-react";
import { BrowserRouter } from "react-router";
import { TooltipProvider } from "@modelsphere/ui";
import { ModelFileList } from "../src/ModelFileList";
import { demoApi } from "./data";
import "./styles.css";

function Preview() {
  return (
    <TooltipProvider>
      <div className="flex h-full flex-col bg-surface-page text-foreground">
        <header className="flex h-13 shrink-0 items-center justify-between border-b border-border bg-background px-4 sm:px-6">
          <div className="flex items-center gap-2.5 text-sm font-semibold">
            <Hexagon className="size-5 text-primary" />
            ModelSphere
          </div>
          <span className="rounded-full border border-border bg-muted px-2.5 py-1 text-xs text-muted-foreground">
            本地预览 · 演示数据
          </span>
        </header>
        <div className="flex min-h-0 flex-1">
          <aside className="hidden w-51 shrink-0 border-r border-border bg-background px-3 py-5 lg:block">
            <p className="px-3 pb-3 text-xs text-muted-foreground">模型服务</p>
            <div className="flex w-full items-center gap-2.5 rounded-md bg-accent px-3 py-2.5 text-sm font-medium text-accent-foreground">
              <FolderKanban className="size-4" />
              模型文件
            </div>
          </aside>
          <main className="mstore-page min-w-0 flex-1 overflow-auto">
            <ModelFileList
              api={demoApi}
              canCreate
              canDelete
              onDeployModel={(item) => {
                window.alert(`即将使用本地模型部署：${item.fullPath} (标签: model.modelsphere.dev/${item.key}=ready)`);
              }}
            />
          </main>
        </div>
      </div>
    </TooltipProvider>
  );
}

createRoot(document.getElementById("root")!).render(
  <BrowserRouter>
    <Preview />
  </BrowserRouter>,
);
