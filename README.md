# rke-nodegroup-autoscaler

Managed Node Group + [Cluster Autoscaler](https://github.com/kubernetes/autoscaler/tree/master/cluster-autoscaler)
cho cluster **RKE1** chạy trên **VNG Cloud** (vServer) hoặc **UCloud** (UHost), không cần `rke up` khi scale.
Chọn cloud bằng `cloudProvider` trong values; riêng UCloud xem [docs/ucloud.md](docs/ucloud.md).

```
Tải tăng → HPA thêm Pod → Pod Pending
        → cluster-autoscaler (cloudProvider=externalgrpc) ──gRPC/mTLS──> nodegroup-provider
        → API của cloud (VNG Cloud / UCloud) tạo VM (user_data chỉ chứa token dùng một lần)
        → VM lấy join script qua HTTPS (NodePort trên node có sẵn) → chạy worker plane của RKE
        → kubelet đăng ký node (label + taint + providerID) → Pod được schedule

Tải giảm → cluster-autoscaler taint + drain node → DeleteNodes
        → xoá VM → VM mất hẳn → xoá Node object
```

## Thành phần

| Thành phần | Vai trò |
|---|---|
| `cluster-autoscaler` (image upstream, không sửa) | Quyết định khi nào scale, node nào bỏ; taint và drain |
| `nodegroup-provider` (repo này) | gRPC `CloudProvider` của provider `externalgrpc`: tạo/xoá VM, cấp join script, xoá Node object, reconcile |
| Helm chart `charts/rke-nodegroup-autoscaler` | Cài cả hai, RBAC tối thiểu, mTLS, ValidatingAdmissionPolicy, NetworkPolicy |

Node mới được dựng **y hệt một worker RKE có sẵn**: provider lấy `docker inspect` của `service-sidekick`,
`nginx-proxy`, `kubelet`, `kube-proxy` trên một worker mẫu, chỉ đổi `--hostname-override`, thêm
`--node-labels`, `--register-with-taints` và `--provider-id`. Đây đúng là việc RKE làm cho một worker
(`services/workerplane.go`), chỉ là không qua `rke up`.

## Mô hình bảo mật

- **Không ai có quyền cluster-admin.**
  - Provider: `nodes` get/list/watch/delete, cùng một ConfigMap state trong namespace của nó. Không đọc được Secret.
  - Cluster Autoscaler: ClusterRole y như chart upstream.
- **Quyền xoá node bị chặn thêm** bằng ValidatingAdmissionPolicy: hai ServiceAccount này chỉ xoá được Node có
  label `rke-autoscaler.io/nodegroup`, nên không xoá được control plane hay worker do RKE quản lý.
- **Chỉ Cluster Autoscaler gọi được provider.**
  - gRPC bắt buộc mTLS: CA riêng của release, chứng chỉ do chart sinh.
  - NetworkPolicy chỉ cho pod Cluster Autoscaler vào cổng gRPC.
- **`user_data` không chứa cert hay key.** Nó chỉ chứa một token ngẫu nhiên:
  - mỗi token chỉ dùng cho một VM;
  - hết hạn sau `bootstrap.tokenTTL`;
  - bị huỷ ngay khi node đăng ký xong.

  VM dùng token để lấy join script qua TLS và kiểm tra server bằng CA nhúng trong `user_data`. Mọi lần bị từ
  chối đều trả cùng một mã 403.
- **Giới hạn còn lại:** cert `kube-node` và `kube-proxy` của RKE1 **dùng chung cho mọi node**.
  - Cert `kube-node` có CN `system:node`, không kèm tên node. Vì vậy Node authorizer và NodeRestriction không áp
    dụng, mà quyền lấy từ RBAC: RKE gắn ClusterRole `system:node` cho group `system:nodes` (`templates/authz.go`).
  - Đã kiểm chứng trên một cluster RKE 1.32 bằng `kubectl auth can-i --as=system:node --as-group=system:nodes`:
    cert này **get/list/watch Secret và ConfigMap ở mọi namespace**, tạo và xoá pod, patch node.
  - Tức là **giữ được `kube-node-key.pem` gần như có quyền admin.**
  - Mọi node RKE hiện có (master lẫn worker) đều đã giữ key này trên đĩa. Giải pháp này thêm các nơi chứa key:
    - bộ nhớ (volume RAM) của pod provider. Với `nodeCerts.hostPath` (khuyến nghị) key được đọc thẳng từ
      `/etc/kubernetes/ssl` của node đang chạy provider, không nằm trong values hay Secret nào; chỉ khi dùng
      `existingSecret`/`files` thì có thêm một Secret;
    - join script truyền qua TLS;
    - đĩa của các VM trong node group.
  - Giải pháp **cố ý không sửa RKE hay cluster hiện tại** (không đổi `cluster.yml`, không `rke up`), nên chấp
    nhận giới hạn này. Muốn bỏ nó phải bật TLS bootstrapping và gỡ binding `system:node`, tức là thay đổi
    cluster, nằm ngoài phạm vi repo này.
  - Cách giảm thiểu mà không động vào RKE:
    - cài chart vào namespace riêng, chỉ admin đọc được Secret;
    - security group chỉ cho subnet của node group gọi NodePort bootstrap;
    - giữ `tokenTTL` ngắn;
    - không tạo image VM từ snapshot một node đã join, vì snapshot sẽ mang theo cert.

## Cài đặt

Yêu cầu:
- Kubernetes 1.30 trở lên, để có ValidatingAdmissionPolicy GA.
- Một **image VM** có Docker cùng phiên bản với cluster. Nên pull sẵn image `rancher/hyperkube` và
  `rancher/rke-tools` để join nhanh.
- **Security group** của VM mới phải cho phép:
  - đi ra port 6443 của control plane;
  - đi ra NodePort bootstrap (mặc định 31443) trên các node trong `bootstrap.nodeIPs`;
  - các port worker của RKE và CNI, giống các worker hiện có.
- Một **tài khoản con của cloud** chỉ có quyền tạo, xem và xoá server: service account (client_id/secret) với VNG
  Cloud, API key (public/private key) chỉ có quyền UHost với UCloud.

```bash
NS=kube-system

# 1. credentials của cloud
kubectl -n $NS create secret generic vngcloud-credentials \
  --from-literal=clientId=... --from-literal=clientSecret=...
#    (UCloud: secret ucloud-credentials với publicKey/privateKey, và cloudProvider: ucloud; xem docs/ucloud.md)

# 2. cert node RKE: không cần làm gì. Với nodeCerts.hostPath=/etc/kubernetes/ssl và provider ghim lên master,
#    provider đọc thẳng 7 file cert từ node (mount từng file, không bao giờ thấy kube-ca-key.pem).
#    Sau `rke cert rotate`: kubectl -n $NS rollout restart deploy/<release>-provider
#    (Cách khác: Secret nodeCerts.existingSecret hoặc nodeCerts.files, xem values.yaml.)

# 3. template worker: không cần làm gì. Provider (ghim lên master, mặc định của chart) tự đọc kubelet,
#    kube-proxy, service-sidekick của master đó và dựng nginx-proxy (xem "Worker template" bên dưới).

# 4. values: xem charts/rke-nodegroup-autoscaler/values.yaml, ví dụ đầy đủ ở ci/test-values-ucloud.yaml
helm upgrade --install ngas charts/rke-nodegroup-autoscaler -n $NS \
  -f values-dev.local.yaml --set nodeCerts.hostPath=/etc/kubernetes/ssl
```

Provider **kiểm tra trước khi chạy** (`internal/preflight`) và từ chối khởi động nếu có điểm lệch:
- `kube-node` và `kube-proxy` không phải cert client do `kube-ca.pem` ký, hoặc key không khớp cert;
- `kube-ca.pem` không phải CA của cluster đang chạy, tức cert copy nhầm từ cluster khác;
- kubeconfig của node không trỏ tới `https://127.0.0.1:6443`;
- image kubelet trong template khác phiên bản kubelet của cluster;
- `CP_HOSTS` trong template khác danh sách control plane hiện tại.

Hai điều kiện cuối thường xảy ra sau một lần `rke up`. Ngoài ra, cert còn dưới 30 ngày là hết hạn thì provider
ghi cảnh báo vào log.

**Cloud-init riêng của bạn** (user, SSH key, cổng sshd, cài gói và Docker): truyền qua `bootstrap.cloudConfig`
(một file `#cloud-config`) và `bootstrap.initScripts` (các script `#!`):

```bash
--set-file bootstrap.cloudConfig=cloud-config.tpl --set-file 'bootstrap.initScripts[0]=custom-init.sh'
```

`user_data` khi đó là multipart, giống `cloudinit_config` của Terraform. Các phần của bạn chạy trước, script join
của provider chạy cuối. Chart giữ các file này trong Secret (không dùng ConfigMap). Tuy vậy nội dung vẫn nằm trong
`user_data` của VM, nơi console cloud và metadata API đều đọc được, nên **đừng để mật khẩu trong đó**.

### Worker template

Provider cần lệnh `docker run` của `service-sidekick`, `nginx-proxy`, `kubelet`, `kube-proxy` mà RKE chạy trên một
worker, để chạy y hệt trên node mới (chỉ đổi hostname, thêm label/taint/`--provider-id` của group).

**Mặc định provider tự lấy từ node control plane nó đang chạy**, không cần file, script hay SSH:
- init container `inspect-control-plane` đọc `docker inspect` của `service-sidekick`, `kubelet`, `kube-proxy` qua
  Docker socket của master (chỉ init container mount socket, chỉ gọi `GET /containers/<tên>/json`; provider không
  thấy socket). Container nào chưa chạy (ví dụ đang `rke up`) thì init container chờ và thử lại;
- kubelet của master khác kubelet của worker đúng ở taint vai trò (`--register-with-taints=node-role.kubernetes.io/
  controlplane...`/`etcd...`): provider bỏ đi, giữ taint của group;
- master không chạy `nginx-proxy`: provider dựng như RKE (`cluster/plan.go` `BuildProxyProcess`): image `rke-tools`
  của `service-sidekick`, network host, `CP_HOSTS` = InternalIP các node có label
  `node-role.kubernetes.io/controlplane=true`.

Chart vì thế mặc định ghim provider lên control plane (`provider.nodeSelector`) và báo lỗi nếu bỏ nodeSelector đó
mà không đưa template bằng tay.

**Sau mỗi lần `rke up` làm thay đổi cluster** (upgrade k8s, đổi tham số kubelet, thêm/bớt control plane): restart
provider để đọc lại.

```bash
kubectl -n $NS rollout restart deploy/<release>-provider
kubectl -n $NS logs deploy/<release>-provider | grep -m1 'nodegroup-provider started'   # kubeletImage, cpHosts
```

**Ghi đè bằng template của một worker** (ví dụ provider không chạy được trên master): đặt `workerTemplate.json`
(`--set-file workerTemplate.json=<file>`) hoặc `workerTemplate.existingConfigMap`. Khi đó phải tự lấy lại template sau
mỗi `rke up`, bằng `scripts/update-worker-template.sh --worker <user>@<worker RKE> --out <file> --context <ctx>`
(thêm `--check` để chỉ kiểm tra) hoặc `ssh -q <worker> 'sudo docker inspect service-sidekick nginx-proxy kubelet
kube-proxy' > <file>`. Template giống nhau giữa các worker của **một** cluster nhưng khác giữa các cluster, không
dùng chung file; nhầm file thì preflight từ chối (so `CP_HOSTS` và version kubelet).

RKE không biết các node của node group nên sẽ không upgrade chúng. Provider
cũng từ chối template có `generate_serving_certificate`, vì khi đó mỗi node cần cert riêng.

### Công cụ triển khai được hỗ trợ

Chart tự sinh và **giữ lại** CA riêng của release cùng các cert gRPC/bootstrap bằng hàm `lookup` của Helm (đọc
Secret đang có trên cluster). `lookup` chỉ chạy khi Helm kết nối thật tới cluster lúc cài:

| Cách triển khai | Có `lookup` | Dùng được |
|---|---|---|
| `helm install` / `helm upgrade` | Có | ✅ |
| `helmfile apply` / `sync` | Có (gọi `helm upgrade`) | ✅ |
| Flux (`HelmRelease`) | Có (helm-controller chạy install/upgrade trong cluster) | ✅ |
| `helm template \| kubectl apply`, Argo CD, Kustomize `helmCharts` | **Không** (render offline) | ❌ |

Với cách không có `lookup`, **mỗi lần render sinh ra CA mới**:
- VM đang boot đã nhận CA cũ trong `user_data`, nên không xác minh được cert bootstrap mới và không join được;
- cluster-autoscaler và provider dùng cặp cert mTLS từ CA khác nhau cho tới khi cả hai restart.

Vì vậy **không dùng chart này với Argo CD hay `helm template`**. Nếu cần GitOps, dùng Flux.

Hai hệ quả nhỏ của `lookup`, không ảnh hưởng tới cluster:
- `helm template` và `--dry-run=client` luôn in ra cert mới. Muốn render đúng giá trị đang chạy, dùng
  `helm template ... --dry-run=server --kube-version <x.y.z>` (chỉ đọc Secret, không ghi gì).
- `helm-diff` bản cũ (ví dụ 3.6) cũng render không có `lookup`, nên `helmfile diff`/`apply` **luôn** báo 4 Secret
  TLS và checksum của 2 Deployment thay đổi, dù lúc apply thật không có gì đổi và không pod nào restart. Để diff
  sạch: `helm plugin update diff`, rồi chạy kèm `--diff-args "--dry-run=server"`.

## Kiểm tra luồng autoscaling

```bash
kubectl create deployment load --image=registry.k8s.io/hpa-example --replicas=1
kubectl set resources deploy/load --requests=cpu=500m
kubectl autoscale deploy/load --cpu-percent=50 --min=1 --max=30
# tạo tải, rồi theo dõi:
kubectl get hpa,pods -w
kubectl -n kube-system get configmap cluster-autoscaler-status -o yaml
kubectl -n kube-system logs deploy/ngas-rke-nodegroup-autoscaler-provider -f
kubectl get nodes -l rke-autoscaler.io/nodegroup -w
```

Nếu pod có toleration hoặc nodeSelector, chúng phải khớp `labels` và `taints` của node group thì Cluster
Autoscaler mới chọn group đó.

Gỡ lỗi trên VM: `/var/log/rke-nodegroup-bootstrap.log`, `docker logs kubelet`.

## Hành vi cần biết

- **Provider không liệt kê server của cloud** (SDK VNG Cloud không có API này). Provider tự ghi lại mọi VM nó tạo vào ConfigMap
  `<release>-provider-state`, và chỉ đụng tới VM có trong đó. Vì có một writer duy nhất nên Deployment chạy
  1 replica với strategy `Recreate`.
- **VM không thành node `Ready` sau `maxProvisionTime`** thì bị báo là lỗi. Cluster Autoscaler sẽ xoá VM đó và
  tạm ngưng scale group đó một thời gian (backoff).
- **Tự sửa node hỏng (node repair):** node của group bị NotReady, mất node object, hoặc VM bị xoá/stop/lỗi thì
  provider tự thay bằng VM mới mà giữ nguyên số lượng node của group. Cách này chạy được cả khi group đang ở
  `minSize`/`maxSize` và không bị backoff của Cluster Autoscaler. VM còn chạy thì tạo node mới trước rồi mới xoá
  node cũ; VM đã chết thì xoá và tạo song song. Có cầu chì chặn sửa hàng loạt khi nhiều node cùng hỏng. Chi tiết
  các trường hợp và thời gian: [docs/node-repair.md](docs/node-repair.md).
- **Đổi cấu hình máy của group (rollout):** đổi flavor/machineType, image, disk hay network của group thì provider
  thay dần node cũ, từng node một: tạo node mới, node mới Ready thì drain (evict, tôn trọng PodDisruptionBudget) rồi
  xoá node cũ. Chi tiết: [docs/rollout.md](docs/rollout.md).
- **Image VM dựng sẵn** (Docker, image đã pull): [docs/vm-image.md](docs/vm-image.md).
- **Node có label của group nhưng VM đã mất** và không có trong state thì bị xoá. Nếu VM vẫn còn, provider chỉ
  ghi log cảnh báo, không tự nhận VM đó về quản lý.
- **Xoá VM chỉ xoá root disk.** Volume dữ liệu đang gắn (PVC) không bao giờ bị xoá theo VM: VNG Cloud
  `deleteAllVolume=false`, UCloud `ReleaseUDisk=false`. Trước khi xoá VM của node Ready, provider chờ CSI detach hết
  volume (`VolumeAttachment`) tối đa 5 phút.
- **Scale từ 0 node:** khai báo đúng `resources` của flavor, vì Cluster Autoscaler dùng nó để mô phỏng node mới.

## Phát triển

```bash
make test           # go test -race
make chart-lint
make chart-template
make image          # docker buildx, linux/amd64
```

Image: `docker.io/binhphuong/rke-nodegroup-autoscaler` (public, linux/amd64 + linux/arm64).

**Một số version cho tất cả:** tag `vX.Y.Z` = `version` = `appVersion` trong `Chart.yaml` = tag image `X.Y.Z`.
Muốn phát hành, nâng cả `version` và `appVersion` trong `Chart.yaml`, commit, rồi tạo tag. `make check-version`
(CI cũng chạy) sẽ chặn nếu bị lệch.

CI (`.github/workflows/ci.yaml`): mỗi lần push sẽ chạy test và lint chart. Tag `vX.Y.Z` thì build image cho
amd64 và arm64, đẩy lên `docker.io/binhphuong/rke-nodegroup-autoscaler:X.Y.Z`, và đẩy chart lên
`oci://registry-1.docker.io/<user>`. Cần hai secret của repo: `DOCKERHUB_USERNAME` và `DOCKERHUB_TOKEN`.

Thông tin deploy của từng cluster (values, template worker thật) để trong `deploy/<cluster>/`. Thư mục này nằm
trong `.gitignore`, không bao giờ được commit.

`internal/protos` là mã sinh từ `externalgrpc.proto` của Cluster Autoscaler, lấy từ tag `cluster-autoscaler-1.32.7`
(Apache-2.0, giữ nguyên header).

## Trạng thái

PoC. Phần đã kiểm chứng:
- unit test của provider: scale up, scale down, failed, timeout, orphan, min/max, node repair (tạo trước, xoá
  ngay khi VM chết, node hồi phục, thay thế thất bại, cầu chì, mỗi group một repair);
- server bootstrap và token;
- render worker plane, kèm kiểm tra cú pháp bash cho các script sinh ra;
- mTLS gRPC chạy thật;
- `helm lint` và `helm template`;
- config do chart sinh được đọc lại bằng chính code Go;
- SAN và chain của các chứng chỉ chart sinh;
- build image `linux/amd64` chạy được;
- `preflight.Template` qua khi chạy với một cluster RKE 1.32.6 thật, bằng template lấy từ worker của chính cluster đó.

**VNG Cloud:** đã chạy thật trên một cluster RKE 1.32.6 (scale up/down, scale từ 0, node repair khi VM bị stop,
bị xoá hoặc kubelet chết, cert node đọc từ master).

**UCloud:** driver (`internal/cloud/ucloud`) mới có unit test với API giả lập (tham số `CreateUHostInstance`, ánh
xạ trạng thái UHost, luồng xoá power off rồi terminate). **Chưa chạy với UCloud thật.**
