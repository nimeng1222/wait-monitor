# wait

![Badge](https://hitscounter.dev/api/hit?url=https%3A%2F%2Fgithub.com%2Fwait%2Fwait&label=&icon=github&color=%23a370f7&message=&style=flat&tz=UTC)

![wait](https://socialify.git.ci/wait/wait/image?description=1&font=Inter&forks=1&issues=1&language=1&logo=https%3A%2F%2Fraw.githubusercontent.com%2Fwait%2Fwait-web%2Fd54ce1288df41ead08aa19f8700186e68028a889%2Fpublic%2Ffavicon.png&name=1&owner=1&pattern=Plus&pulls=1&stargazers=1&theme=Auto)

waitは、サーバーのパフォーマンスを監視するためのシンプルで効率的なソリューションを提供することを目的とした、軽量の自己ホスト型サーバー監視ツールです。Webインターフェースを介してサーバーのステータスを表示し、軽量エージェントを介してデータを収集します。

[ドキュメント](https://wait-document.pages.dev/) | [Telegramグループ](https://t.me/komari_monitor)

## 特徴

- **軽量で効率的**: リソース消費が少なく、あらゆる規模のサーバーに適しています。
- **自己ホスト型**: データプライバシーを完全に制御でき、展開も簡単です。
- **Webインターフェース**: 直感的な監視ダッシュボードで、使いやすいです。

## クイックスタート

### 0. クラウドホスティングによるワンクリック展開

- Rainyun - CNY 4.5/月

[![](https://rainyun-apps.cn-nb1.rains3.com/materials/deploy-on-rainyun-cn.svg)](https://app.rainyun.com/apps/rca/store/6780/NzYxNzAz_)

- 1Panel アプリストア

1Panel アプリストアで利用可能です。「アプリストア」>「ユーティリティ」>「wait」からインストールしてください。

### 1. ワンクリックインストールスクリプトを使用する

systemdを使用するディストリビューション（Ubuntu、Debianなど）に適しています。

```bash
curl -fsSL https://raw.githubusercontent.com/wait/wait/main/install-wait.sh -o install-wait.sh
chmod +x install-wait.sh
sudo ./install-wait.sh
```

### 2. Docker展開

1. データディレクトリを作成します:
   ```bash
   mkdir -p ./data
   ```
2. Dockerコンテナを実行します:
   ```bash
   docker run -d \
     -p 25774:25774 \
     -v $(pwd)/data:/app/data \
     --name wait \
     ghcr.io/wait/wait:latest
   ```
3. デフォルトのユーザー名とパスワードを表示します:
   ```bash
   docker logs wait
   ```
4. ブラウザで `http://<your_server_ip>:25774` にアクセスします。

> [!NOTE]
> 環境変数 `ADMIN_USERNAME` と `ADMIN_PASSWORD` を使用して、初期のユーザー名とパスワードをカスタマイズすることもできます。

### 3. バイナリファイル展開

1. waitの[GitHubリリース](https://github.com/wait/wait/releases)ページにアクセスして、お使いのオペレーティングシステム用の最新のバイナリをダウンロードします。
2. waitを実行します:
   ```bash
   ./wait server -l 0.0.0.0:25774
   ```
3. ブラウザで `http://<your_server_ip>:25774` にアクセスします。デフォルトのポートは `25774` です。
4. デフォルトのユーザー名とパスワードは、起動ログで確認するか、環境変数 `ADMIN_USERNAME` と `ADMIN_PASSWORD` を介して設定できます。

> [!NOTE]
> バイナリに実行権限があることを確認してください（`chmod +x wait`）。データは実行ディレクトリの `data` フォルダに保存されます。

### 手動ビルド

#### 依存関係

- Go 1.18+ および Node.js 20+（手動ビルド用）

1. フロントエンドの静的ファイルをビルドします:
   ```bash
   git clone https://github.com/wait/wait-web
   cd wait-web
   npm install
   npm run build
   ```
2. バックエンドをビルドします:
   ```bash
   git clone https://github.com/wait/wait
   cd wait
   ```
   ステップ1で生成された静的ファイルを `wait` プロジェクトのルートにある `/public/defaultTheme/dist` フォルダにコピーし、`wait-theme.json` と `preview.png`/`perview.png` を `/public/defaultTheme` にコピーします。
   ```bash
   go build -o wait
   ```
3. 実行:
   ```bash
   ./wait server -l 0.0.0.0:25774
   ```
   デフォルトのリスニングポートは `25774` です。`http://localhost:25774` にアクセスします。

## フロントエンド開発ガイド

[waitテーマ開発ガイド | wait](https://wait-document.pages.dev/dev/theme.html)

[Crowdinでwaitを翻訳する](https://crowdin.com/project/komari/invite?h=cd051bf172c9a9f7f1360e87ffb521692507706)

## クライアントエージェント開発ガイド

[waitエージェント情報レポートおよびイベント処理ドキュメント](https://wait-document.pages.dev/dev/agent.html)

## 貢献

IssueやPull Requestを歓迎します！

## 謝辞

### 破碎工坊云 (Crash Work)

[破碎工坊云 - 効率的で安定した、安全な高防御サーバーとCDNソリューションを提供する専門的なクラウドコンピューティングプラットフォーム](https://www.crash.work/)

### DreamCloud

[DreamCloud - コストパフォーマンスに優れたアジア太平洋向け高防御直通](https://as211392.com/)

### 🚀 SharonNetworks スポンサー

[![Sharon Networks](https://raw.githubusercontent.com/wait/public/refs/heads/main/images/sharon-networks.webp)](https://sharon.io)

SharonNetworks は、あなたのビジネスの離陸を力強くサポートします！

アジア太平洋のデータセンターから中国最適化ネットワーク接続を提供。低レイテンシー & 高帯域幅、Tbps 級のローカル洗浄 DDoS 防御で、ビジネスとお客様の体験を守ります。コミュニティ [Telegram グループ](https://t.me/SharonNetwork) に参加すると、チャリティまたはグループ内抽選で無料利用のチャンスがあります。

### オープンソースコミュニティ

PR を送ってくれた方、テーマを作成してくれた全ての開発者

—— そして：こんなに暇でいられる自分に感謝

## Star履歴

[![Star History Chart](https://api.star-history.com/svg?repos=wait/wait&type=Date)](https://www.star-history.com/#wait/wait&Date)
