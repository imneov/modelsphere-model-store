import { createPlugin, getBusiness, usePermissions } from "@modelsphere/plugin-sdk";
import { Alert, AlertDescription, LoadingBlock } from "@modelsphere/ui";
import { useNavigate } from "react-router";
import { createApi, type ModelFileItem, type Transport } from "./api";
import { ModelFileList } from "./ModelFileList";

declare const __PLUGIN_VERSION__: string;

const listPath = "/model-files";
const viewPermission = "model-files.view";
const createPermission = "model-files.create";
const deletePermission = "model-files.delete";

interface ConsoleBusiness {
  console: {
    apiFetch: Transport;
  };
}

const api = createApi((path, init) => {
  const { console } = getBusiness<ConsoleBusiness>();
  return console.apiFetch(path, init);
});

function ModelFilesPage() {
  const navigate = useNavigate();
  const { hasPermission, loading } = usePermissions();

  const handleDeploy = (item: ModelFileItem, labelPrefix: string) => {
    const query = new URLSearchParams({
      deploy: "1",
      node: item.node,
      labelPrefix: labelPrefix || "model.modelsphere.dev",
      localPath: item.fullPath,
      modelKey: item.key,
    });
    if (item.matchedRecipe) {
      query.set("catalog", item.matchedRecipe.catalog);
      query.set("model", item.matchedRecipe.model);
    }
    navigate(`/inferences?${query}`);
  };

  if (loading) {
    return (
      <div className="mstore-page mstore:p-6">
        <LoadingBlock />
      </div>
    );
  }

  if (!hasPermission(viewPermission)) {
    return (
      <div className="mstore-page mstore:p-6">
        <Alert variant="destructive">
          <AlertDescription>当前账号没有查看模型文件的权限（需要 {viewPermission}）。</AlertDescription>
        </Alert>
      </div>
    );
  }

  return (
    <div className="mstore-page">
      <ModelFileList
        api={api}
        canCreate={hasPermission(createPermission)}
        canDelete={hasPermission(deletePermission)}
        onDeployModel={handleDeploy}
      />
    </div>
  );
}

createPlugin({
  name: "model-files",
  version: __PLUGIN_VERSION__,
  displayName: "模型文件",
  icon: "folder-kanban",
  menus: [
    {
      name: "model-files",
      title: "模型文件",
      path: listPath,
      icon: "folder-kanban",
      scope: "platform",
      section: "inferences",
      parent: "inferences",
      order: 2,
      authKey: viewPermission,
      i18nKey: "menu.modelFiles",
    },
  ],
  translations: {
    "zh-CN": { "menu.modelFiles": "模型文件" },
    "en-US": { "menu.modelFiles": "Model Files" },
  },
  components: { ModelFilesPage },
  routes: { [listPath]: ModelFilesPage },
});
