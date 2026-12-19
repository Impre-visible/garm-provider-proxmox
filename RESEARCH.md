# Étude de faisabilité : de nouveaux types d'invités dans l'interface Proxmox VE

*19 décembre 2026. Travail de recherche uniquement : aucun code n'a été écrit, et le serveur pve1 n'a pas été touché.*

---

## 0. Méthode, sources et conventions

**Code source.** Douze dépôts ont été clonés depuis `git.proxmox.com` le 19/12/2026 : pve-manager, proxmox-widget-toolkit, qemu-server, pve-container, pve-guest-common, pve-cluster, pve-access-control, pve-ha-manager, pve-firewall, pve-storage, pve-common et pve-http-server.

- **PVE 9** correspond à la branche `master` de chaque dépôt. Pour pve-manager, c'est la version 9.3.1, dernier commit le 17/12/2026.
- **PVE 8** correspond à `stable-8` (pve-manager 8.4.22, pve-storage) ou à `stable-bookworm` (les autres dépôts).
- Les dépôts pve-network (SDN), pve-xtermjs, proxmox-notify (Rust) et la bibliothèque ExtJS n'ont **pas** été clonés. Ce qui en est dit est marqué comme non vérifié.

**Notation des références.** Une référence se lit `dépôt : chemin : fonction`. Les commits sont cités par leur hash court. Sauf mention contraire, les numéros de ligne correspondent à `master` au 19/12/2026.

**Degré de certitude.** Chaque affirmation importante porte un marqueur :

| Marqueur | Signification |
|---|---|
| **[V]** | Vérifié dans le code source cloné |
| **[W]** | Lu sur une page web (URL donnée), en général par un agent de recherche |
| **[S]** | Supposition, estimation ou information non vérifiée, à confirmer (souvent par le prototype) |

**Versions.** PVE 9.3 est sortie le 25/11/2026 [W] (<https://pve.proxmox.com/wiki/Roadmap>). Le paquet pve-manager 9.3.0 porte la même date dans `debian/changelog` [V]. Le serveur pve1 est encore en 9.2, donc tout ce qui est marqué « 9.3 » ne s'y appliquera qu'après la mise à jour.

**Fin de vie de PVE 8.** L'annonce de la 9.3 dit : « Proxmox VE 8 reached its end of life in August 2026 » [W] (<https://forum.proxmox.com/threads/proxmox-virtual-environment-9-3-released.187799/>). C'est cohérent avec le dernier commit de `pve-manager/stable-8`, daté du 26/08/2026 [V].

**Scripts d'exploration.** Ce ne sont que des `grep`, `git log -S`, `git log -L` et `git show`. Les principaux sont listés en annexe A, pour pouvoir refaire chaque vérification.

---

## 1. Verdict

**Faisable, avec des limites nettes.**

1. On peut afficher des objets Docker ou Kubernetes dans l'arbre, sous leur nœud, avec des onglets propres à leur type. Il suffit de surcharger à l'exécution quatre ou cinq points de l'interface ExtJS (le store des ressources, les icônes de l'arbre, le choix du panneau, le menu contextuel) depuis un petit JS chargé après `pvemanagerlib.js`.
2. Aucune API officielle ne charge ce JS. Il faut l'une de ces trois voies :
   - une ligne ajoutée dans `index.html.tpl` et réappliquée par un trigger dpkg ;
   - un reverse proxy devant l'interface ;
   - une extension de navigateur.

   Le staff Proxmox a refusé les « includes JS » en 2022, 2025 et 2026 [W].
3. Côté serveur, rien ne s'ajoute sans patch : `/cluster/resources`, la vmlist de pmxcfs (en C), les chemins d'ACL et les privilèges sont des listes fermées [V]. Il faut donc un service à côté. Il authentifie l'utilisateur avec son ticket PVE et réutilise les chemins d'ACL qui existent déjà (`/nodes/{node}`, `/pool/{pool}`).
4. Certaines choses restent natives : les tâches (UPID) dans le journal des tâches, l'affichage des tags, et la synchronisation en cluster via `/etc/pve` et le canal clé-valeur de pmxcfs [V].
5. D'autres restent hors de portée sans patch lourd : HA, vzdump, réplication, migration, pare-feu, membres de pool, ACL par objet et graphiques RRD natifs [V].
6. Face aux mises à jour, le risque se concentre sur ces quelques points d'accroche ExtJS internes. Ils sont stables (`setContent` n'a pas changé sur le fond depuis 2016 [V]), mais rien n'est garanti : le JS doit se désactiver proprement plutôt que casser l'interface.
7. Proxmox veut migrer à terme son interface vers Rust/Yew, sans date [W]. Un SDK **déclaratif** (manifeste et schémas JSON) survivra à cette migration ; du code ExtJS, non.
8. Le meilleur précédent vient de sortir. En 9.3, l'interface génère le formulaire des plugins de stockage tiers à partir de leur schéma (`GET /plugins/storage/plugin`) [V]. C'est le modèle à copier, et la base d'une future proposition upstream.
9. **Recommandation : l'architecture B** (un service à côté, un petit JS de chargement et un manifeste déclaratif), conçue pour pouvoir basculer vers D si Proxmox ouvre une API.
10. Ordre de grandeur, à affiner [S] : un prototype « Docker en lecture seule » demande 2 à 3 semaines de travail, et un SDK utilisable par d'autres 2 à 3 mois.

---

## 2. Réponses aux questions

### Q1. Le parcours complet d'une VM ou d'un CT aujourd'hui

#### Schéma

```mermaid
flowchart LR
  subgraph Navigateur
    RS[PVE.data.ResourceStore<br/>GET /cluster/resources toutes les ~3 s]
    RT[PVE.tree.ResourceTree<br/>vue Serveur : groupé par node]
    WS[PVE.StdWorkspace<br/>treeTypeToClass]
    QC[PVE.qemu.Config / pveLXCConfig<br/>sous-classes de PVE.panel.Config]
    RS --> RT -->|clic| WS --> QC
  end
  subgraph pveproxy/pvedaemon
    API[/api2/json/.../]
    RES[API2::Cluster::resources]
    NEXT[API2::Cluster::nextid]
    TASK[RESTEnvironment::fork_worker<br/>UPID]
    ACL[RPCEnvironment::check<br/>/vms/VMID, VM.*]
  end
  subgraph pmxcfs[/etc/pve - pmxcfs]
    CONF[nodes/NODE/qemu-server/VMID.conf<br/>nodes/NODE/lxc/VMID.conf]
    VML[vmlist en mémoire<br/>.vmlist]
    KV[kvstore : rrd/*, kv/*, tasklist]
    USR[user.cfg : ACL, pools]
    HA[ha/resources.cfg vm:ID ct:ID]
    FW[firewall/VMID.fw]
  end
  STATD[pvestatd toutes les 10 s] -->|broadcast_rrd pve-vm-9.0/VMID| KV
  STATD -->|broadcast_tasklist| KV
  KV -->|update_rrd_data| RRD[(rrdcached<br/>/var/lib/rrdcached/db/pve-vm-9.0/VMID)]
  CONF -->|memdb_recreate_vmlist| VML
  RES --> VML & KV & USR & HA
  RS --> RES
  QC --> API --> ACL
  API --> TASK --> LOGS[(/var/log/pve/tasks)]
```

#### Étape par étape

| # | Étape | Ce qui se passe | Référence [V] |
|---|---|---|---|
| 1 | Allocation du VMID | `GET /cluster/nextid` parcourt les ID de la vmlist à partir de `lower` (100 par défaut, option `next-id` de datacenter.cfg). Avec `next-id: unique`, il passe par `PVE::GuestID::get_next_unused_id`, qui consulte le fichier `virtual-guest/used-guest-ids`. Aucun VMID n'est réservé : un doublon n'est refusé qu'à la création du fichier, quand pmxcfs renvoie `EEXIST` si le même VMID existe ailleurs. | pve-manager : `PVE/API2/Cluster.pm` : `nextid` ; pve-guest-common : `PVE/GuestID.pm` ; pve-cluster : `src/pmxcfs/memdb.c` : `memdb_pwrite` (appelé par `memdb_create` et `memdb_write`) → `vmlist_different_vm_exists` (l. 720-722) ; `memdb_rename` (l. 1134-1139) |
| 2 | Configuration | Le fichier `/etc/pve/nodes/<node>/qemu-server/<vmid>.conf` (ou `.../lxc/<vmid>.conf`) appartient au nœud propriétaire. `/etc/pve/qemu-server` et `/etc/pve/lxc` sont des liens vers le nœud local. | pve-cluster : `src/pmxcfs/pmxcfs.c` l. 673-685 (`cfs_plug_link_new`) |
| 3 | vmlist | pmxcfs parcourt `nodes/*/{qemu-server,openvz,lxc}/`, tient une table vmid → {node, type, version} et l'expose dans `/etc/pve/.vmlist` et par IPC. | `memdb.c` : `dir_contain_vm_config`, `memdb_recreate_vmlist` ; `status.c` : `cfs_create_vmlist_msg` ; `PVE/Cluster.pm` : `cfs_update`, `get_vmlist` |
| 4 | Identité (9.3) | La propriété `meta` porte `uid` (20 caractères base32, 100 bits aléatoires) et `rtime`, qui suivent l'invité à travers migrations, sauvegardes et restaurations. | pve-guest-common : `PVE/GuestIdentity.pm` |
| 5 | État et RRD | Toutes les 10 s, pvestatd lit l'état des VM puis envoie une ligne `uptime:name:status:template:...` sous la clé `pve-vm-9.0/<vmid>`. pmxcfs la diffuse à tous les nœuds et l'écrit dans rrdcached. `rrd_dump` renvoie le dernier échantillon. | pve-manager : `PVE/Service/pvestatd.pm` : `update_qemu_status`, `update_lxc_status`, `$updatetime = 10` ; pve-cluster : `status.c` : `update_rrd_data` ; `Cluster.pm` : `broadcast_rrd`, `rrd_dump` |
| 6 | `/cluster/resources` | Pour chaque VMID de la vmlist, l'API calcule les statistiques (`extract_vm_stats`), lit `lock`, `tags` et `meta` dans la config par un chemin rapide en C, ajoute le pool (user.cfg) et l'état HA, puis filtre selon `VM.Audit` sur `/vms/<vmid>`. | `PVE/API2/Cluster.pm` : `resources` ; `PVE/API2Tools.pm` : `extract_vm_stats` ; `Cluster.pm` : `get_guest_config_properties` |
| 7 | Tâches | `fork_worker(type, id, user, code)` crée un UPID `UPID:node:pid:pstart:starttime:type:id:user:`. Le journal va dans `/var/log/pve/tasks/<X>/<UPID>`, la liste active dans `/var/log/pve/tasks/active` (verrou `.active.lock`), l'historique dans `index`. pvestatd diffuse la liste (`broadcast_tasklist`), que `/cluster/tasks` relit. | pve-common : `PVE/RESTEnvironment.pm` : `fork_worker`, `active_workers` ; `PVE/UPID.pm` ; pve-manager : `pvestatd.pm` : `update_status` |
| 8 | ACL | Le chemin est `/vms/<vmid>`. Les privilèges `VM.*` viennent d'une liste figée. `check_path` n'accepte que `/vms/[1-9][0-9]{2,}`. | pve-access-control : `src/PVE/AccessControl.pm` : `$privgroups`, `check_path` |
| 9 | Tags | Propriété `tags` dans la config de l'invité. Style, tags enregistrés et droits d'accès se règlent dans datacenter.cfg (`tag-style`, `registered-tags`, `user-tag-access`), et les droits sont vérifiés par `assert_tag_permissions`. | pve-cluster : `PVE/DataCenterConfig.pm` l. 595-612 ; pve-guest-common : `GuestHelpers.pm` : `assert_tag_permissions` |
| 10 | Pools | Les lignes `pool:` de user.cfg contiennent des VMID et des stockages, plus des VNets depuis 9.2.34. | pve-manager : `PVE/API2/Pool.pm` : `update_pool` |
| 11 | HA | `ha/resources.cfg` contient des identifiants `vm:<vmid>` et `ct:<vmid>`. Seuls les plugins PVEVM et PVECT sont enregistrés. | pve-ha-manager : `src/PVE/HA/Env/PVE2.pm` l. 23-30 |
| 12 | vzdump | Les classes de plugins sont figées (`PVE::VZDump::QemuServer`, `PVE::VZDump::LXC`) et les noms de fichiers suivent le modèle `vzdump-<vmtype>-<vmid>`. | pve-manager : `PVE/VZDump.pm` l. 59, 936 |
| 13 | Réplication | `replication.cfg` contient des tâches nommées `<vmid>-<n>`. La classe de l'invité est choisie selon son type. | pve-guest-common : `PVE/Replication.pm` ; pve-manager : `PVE/API2/Replication.pm` (2 tests de type) |
| 14 | Pare-feu | `/etc/pve/firewall/<vmid>.fw`. pve-firewall lit la vmlist et ne traite que qemu et lxc, avec des interfaces `tap<vmid>i<n>` et `veth<vmid>i<n>`. | pve-firewall : `src/PVE/Firewall.pm` l. 3894-3910, 4641, 4691 |
| 15 | Migration | La migration passe par `QemuMigrate` ou `LXC::Migrate`, toutes deux dérivées d'`AbstractMigrate`. À la fin, `move_config_to_node` fait un simple `rename()` dans pmxcfs, et la vmlist suit. | pve-guest-common : `AbstractConfig.pm` : `move_config_to_node` ; qemu-server : `QemuMigrate.pm` : `phase3` |
| 16 | Consoles | `/nodes/{n}/qemu/{id}/vncproxy` ou `termproxy` renvoie un ticket VNC et un port, puis la connexion passe par `vncwebsocket`. L'interface ouvre `/?console=kvm&novnc=1` ou `&xtermjs=1`. | qemu-server : `PVE/API2/Qemu.pm` (`vncproxy`, `termproxy`, `vncwebsocket`) ; pve-container : `PVE/API2/LXC.pm` (idem) ; pve-manager : `pveproxy.pm` : `get_index` |
| 17 | Interface | `ResourceStore` interroge `/cluster/resources` (intervalle de 3 s, plus le double du temps de réponse). L'arbre groupe les éléments selon la vue. Au clic, une table `treeTypeToClass` choisit le panneau. Le clic droit appelle `PVE.Utils.createCmdMenu`, le double-clic `PVE.Utils.openTreeConsole`. | pve-manager : `www/manager6/data/ResourceStore.js` ; widget-toolkit : `src/data/UpdateStore.js` (`interval: 3000`) ; `tree/ResourceTree.js` ; `Workspace.js` : `onLogin` ; `Utils.js` |

### Q2. Les points d'extension officiels

Une seule famille de plugins charge du code tiers : le stockage. Tous les autres « plugins » sont des classes SectionConfig enregistrées en dur.

| Point d'extension | Ce qu'il permet | Code tiers chargé ? | Utile ici ? | Référence |
|---|---|---|---|---|
| **Plugins de stockage** `PVE::Storage::Custom::*` | Un module Perl déposé dans `/usr/share/perl5/PVE/Storage/Custom/` ajoute un type de stockage. Versionné par `APIVER` (17 en 9.3, 11 en 8.4) et `APIAGE` (8 en 9.3). | **Oui** : chargé dans tous les démons PVE | Non pour les invités. C'est le seul crochet qui exécute du Perl tiers dans pveproxy ou pvedaemon ; on pourrait le détourner pour enregistrer des routes d'API, mais c'est un hack (voir Q6). | [V] pve-storage : `src/PVE/Storage.pm` l. 47-51, 134-170 |
| **Métadonnées UI des plugins de stockage** (9.3) | `GET /plugins/storage/plugin` décrit chaque plugin : origine, contenus, schéma des propriétés avec les indices `title`, `x-advanced`, `x-hidden`, `sensitive` et `display-name`. L'interface en génère le dialogue (`PVE.storage.CustomInputPanel`). | Non (données uniquement) | **Comme modèle**, oui : c'est exactement l'approche déclarative recherchée. | [V] pve-manager : `PVE/API2/Plugins.pm` (commit 37d5cbd1, 13/11/2026), `www/manager6/dc/StorageView.js` (b3781b97) ; pve-storage : `ApiChangeLog` (version 17), `src/PVE/API2/Plugins/Storage/Plugin.pm` |
| **Fournisseurs de sauvegarde** (9.0) | Sauvegarde vers un tiers, via un plugin de stockage (`new_backup_provider`). | Oui (via le stockage) | Non : ils ne couvrent que les invités qemu et lxc. | [V] pve-storage : `Plugin.pm` : `new_backup_provider` ; pve-manager : changelog 9.0 |
| **Hookscripts d'invité** | Option `hookscript` par invité, appelée aux phases pre-start, post-start, pre-stop et post-stop. | Script externe | Seulement pour réagir au cycle de vie d'une VM ou d'un CT. | [V] pve-guest-common : `GuestHelpers.pm` : `exec_hookscript` |
| **Hook vzdump** (`--script`) | Script appelé à chaque phase de la sauvegarde. | Script externe | Non. | [S] (documenté, non relu ici) |
| **Notifications** | `PVE::Notify::notify(severity, template, data, fields)` ; cibles sendmail, smtp, gotify, webhook ; règles de correspondance. | Non (les cibles sont configurables) | **Oui, en sortie** : le service à côté peut envoyer ses alertes par le système de notifications. Où se trouvent les modèles, et peut-on les surcharger ? Ce code est en Rust, non cloné. | [V] pve-cluster : `src/PVE/Notify.pm` ; [S] pour les modèles |
| **Ressources HA** | Plugins SectionConfig `PVE::HA::Resources::*` | **Non** : PVEVM et PVECT sont enregistrés en dur | Non sans patch de pve-ha-manager. | [V] `HA/Env/PVE2.pm` l. 23-30 |
| **Serveurs de métriques externes** | Graphite, InfluxDB, OpenTelemetry | Non (enregistrés en dur) | Non. | [V] pve-manager : `PVE/ExtMetric.pm` l. 12-14 |
| **Tâches planifiées** (jobs.cfg) | VZDump, RealmSync | Non (enregistrés en dur) | Non. | [V] pve-manager : `PVE/Jobs.pm` l. 10-15 |
| **Canal clé-valeur de pmxcfs** | `broadcast_node_kv($key, $data)` et `get_node_kv($key)` : données par nœud, diffusées à tout le cluster, en mémoire, 32 Kio par clé. Le commentaire du code indique un usage pour des données d'état. Sert à SDN, network et à la version des nœuds. | API Perl publique de PVE::Cluster | **Oui** : c'est le bon canal pour qu'un service à côté publie ses objets à tout le cluster sans réseau supplémentaire. | [V] pve-cluster : `src/PVE/Cluster.pm` : `broadcast_node_kv` (ajouté par a26b18e, 16/05/2019, « add generic data broadcast interface ») |
| **Verrou de cluster générique** | `cfs_lock_domain($nom, ...)` | API Perl | Oui, pour sérialiser les écritures du service dans `/etc/pve`. | [V] `Cluster.pm` : `cfs_lock_domain` |
| **Descriptions de tâches dans l'UI** | `Proxmox.Utils.override_task_descriptions({...})` | Fonction JS publique de la boîte à outils | Oui, pour nommer nos types de tâches. | [V] widget-toolkit : `src/Utils.js` l. 796-835 |
| **Fichiers arbitraires dans `/etc/pve`** | pmxcfs accepte n'importe quel chemin, à quelques limites près : 1 Mio par fichier, 128 Mio au total, lecture seule sans quorum. En revanche, `cfs_register_file` refuse tout fichier absent de la liste `$observed` (« unknown file »). | — | Oui : stocker la config du plugin dans `/etc/pve/<plugin>/`, lue et écrite directement, sans passer par `cfs_read_file`. | [V] `memdb.h` l. 30-31 ; `cfs-plug-memdb.c` : `tree_entry_stat` (quorum) ; `Cluster.pm` : `cfs_register_file` |

**Conclusion.** Pour ce projet, les points d'extension utiles sont :

- le canal clé-valeur de pmxcfs ;
- le verrou de domaine ;
- les fichiers dans `/etc/pve` ;
- les notifications ;
- le système de tâches (UPID) ;
- `override_task_descriptions` ;
- et, surtout, le **modèle** des métadonnées de stockage de la 9.3.

Aucun ne permet d'ajouter un type d'invité.

### Q3. Où qemu et lxc sont codés en dur

#### Tableau

| Composant | Fichier : fonction | Codé en dur | Conséquence pour un nouveau type |
|---|---|---|---|
| pmxcfs (C) | `memdb.c` : `dir_contain_vm_config`, `memdb_recreate_vmlist` ; `status.c` : `vminfo_type_to_string`, `vmlist_hash_insert_vm`, `vmlist_register_vm` ; `status.h` : `VMTYPE_QEMU=1`, `VMTYPE_OPENVZ=2`, `VMTYPE_LXC=3` | Seuls les dossiers `qemu-server`, `openvz` (resté depuis la 6.x, marqué « FIXME remove ») et `lxc` alimentent la vmlist. `vmlist_hash_insert_vm` rejette tout autre type (`g_return_val_if_fail`). | **Impossible d'entrer dans la vmlist sans recompiler pmxcfs.** Pas de VMID, pas de nextid, pas d'unicité garantie. |
| PVE::Cluster | `Cluster.pm` : `$observed`, `cfs_register_file` | Liste fermée des fichiers « observés », qui contient `/qemu-server/`, `/openvz/` et `/lxc/`. | Pas de `cfs_read_file` ou `cfs_write_file` pour nos fichiers : il faut les lire directement. |
| RRD (C) | `status.c` : `update_rrd_data` | Seuls les préfixes de clé node, vm et storage sont acceptés ; le reste tombe dans `keyerror`. | Pas de RRD natif pour un nouveau type. Curiosité : la partie « vmid » d'une clé `pve-vm-9.0/...` n'est pas forcée en numérique (seuls `/` et la chaîne vide sont refusés), mais l'API ne lit ces fichiers que pour de vrais VMID. À ne pas exploiter. |
| `/cluster/resources` | pve-manager : `API2/Cluster.pm` : `resources` | Paramètre `type` ∈ {vm, storage, node, sdn} ; types renvoyés ∈ {node, storage, pool, qemu, lxc, openvz, sdn, network}. Chaque type a sa propre section de code. | **Nos objets n'y apparaissent pas sans patch.** Il faut les injecter côté navigateur. |
| Allocation d'ID | `API2/Cluster.pm` : `nextid` ; `Cluster.pm` : `check_vmid_unused` (le message ne connaît que « VM » et « CT ») | — | Partager l'espace des VMID exposerait aux collisions. |
| ACL | pve-access-control : `AccessControl.pm` : `check_path` (expression régulière fermée), `$privgroups`, `verify_privname` ; `API2/ACL.pm` l. 197 | Chemins acceptés : `/`, `/access...`, `/nodes...`, `/pool...`, `/sdn...`, `/storage...`, `/vms/<id≥100>`, `/mapping...`. La liste des privilèges est figée, et `parse_user_config` ignore avec un avertissement tout chemin ou privilège inconnu. | **Pas de chemin `/docker/...` ni de privilège `Docker.*` sans patch.** Il faut réutiliser des chemins et des privilèges qui existent. |
| Pools | `API2/Pool.pm` : `update_pool` | Membres : `vms`, `storage`, `network`. | Pas de membre « docker ». Le pool d'un objet doit être stocké par le plugin. |
| HA | `HA/Env/PVE2.pm` ; `HA/Config.pm` : `parse_vmid_or_sid` | Plugins PVEVM et PVECT seulement. | Pas de HA. |
| vzdump | `PVE/VZDump.pm` l. 59 (`@pve_vzdump_classes`), l. 910-984 | Types qemu et lxc, extensions `.vma` et `.tar`. | Pas de sauvegarde native. |
| Pare-feu | `pve-firewall/src/PVE/Firewall.pm` l. 3894-3910 | Types qemu et lxc, interfaces tap et veth. | Pas de pare-feu par objet. Et Docker sur l'hôte entre en conflit avec iptables : voir les risques. |
| Réplication et migration | pve-manager : `API2/Replication.pm` ; `API2/Nodes.pm` (10 tests `eq 'qemu'`/`'lxc'`, dont migrateall, startall et stopall) ; `API2/Cluster/BulkAction/Guest.pm` (5) | — | Rien de natif. |
| Routes d'API | pve-manager : `API2.pm` ; `API2/Nodes.pm` l. 117-123 (sous-classes `qemu` et `lxc` de `/nodes/{node}`) | Enregistrées statiquement. | Pas de `/nodes/{node}/docker` sans patch (voir Q6). |
| Console du nœud | `API2/Nodes.pm` : `$shell_cmd_map`, `get_shell_command` | Seulement `login`, `upgrade` et `ceph_install`, et seulement pour `root@pam`. | Impossible de lancer `docker exec` par le termproxy officiel. Il faut notre propre websocket. |
| Interface : arbre | `tree/ResourceTree.js` : `typeDefaults` (statique), `getTypeOrder`, `nodeSortFn`, `idMapFn` | Icônes et libellés par type ; tri « invité » réservé à qemu et lxc. | **Surchargeable à l'exécution** : `typeDefaults` est un objet statique modifiable. Un type inconnu est trié avec l'ordre 9. |
| Interface : panneau | `Workspace.js` : `onLogin` (table locale `treeTypeToClass`) | Un type inconnu ouvre `pvePanelConfig`, un panneau générique vide. | **Surchargeable** via `PVE.StdWorkspace.setContent`, méthode d'instance qui reçoit la config du panneau. |
| Interface : menus et console | `Utils.js` : `createCmdMenu`, `openTreeConsole`, `openConsoleWindow`, `get_object_icon_class` | Types qemu, lxc, node, tag et pool. | Surchargeables (fonctions d'un singleton), **à condition de le faire avant la création de l'arbre**, qui garde une référence à `createCmdMenu`. |
| Interface : vues | `form/ViewSelector.js` | La vue Pool ne montre que qemu, lxc et pool ; la vue Tags que qemu, lxc, node et storage. | Surchargeable en enveloppant `getViewFilter`. |
| Interface : ailleurs | 131 occurrences de `'qemu'`/`'lxc'` dans 40 fichiers de `www/manager6` (Restore 15, VMSelector 8, Snapshot 6...) | — | Sans importance : ces écrans ne concernent pas nos objets. |

#### Les questions précises

- **La vmlist n'accepte-t-elle vraiment que qemu-server et lxc ?** Oui, plus `openvz`, un vestige. Le test est fait en C à trois endroits : le nom de dossier (`dir_contain_vm_config`), le parcours (`memdb_recreate_vmlist`) et l'insertion (`vmlist_hash_insert_vm`) [V]. C'est identique sur `stable-bookworm`, donc en PVE 8 [V].
- **Peut-on créer des privilèges ou des chemins d'ACL personnalisés sans patch ?** Non. Un rôle personnalisé peut seulement regrouper des privilèges existants. `PUT /access/acl` refuse tout chemin qui ne correspond pas à `check_path` [V], et le parseur de user.cfg ignore les chemins et privilèges inconnus en avertissant [V].
- **Ce qu'on peut faire quand même.** Un privilège existant peut être accordé sur n'importe quel chemin valide. Par exemple, `VM.PowerMgmt` sur `/nodes/pve1` ou `/pool/docker` n'a aucun effet pour PVE lui-même : les VM sont vérifiées sur `/vms/<id>`, qui hérite de `/vms` et de `/`, pas de `/nodes`. Ces combinaisons forment donc un espace de noms libre que notre service peut interpréter (voir § 4.4).

### Q4. Études de cas : comment Proxmox a ajouté « sdn », « network », « pool » et les images OCI

#### « sdn » (2019-2020, par Alexandre Derumier, contributeur extérieur)

| Couche | Ce qui a été touché | Référence [V] |
|---|---|---|
| Nouveau dépôt backend | `pve-network` (libpve-network-perl). pve-manager le charge s'il est présent (`$have_sdn = eval { require PVE::API2::Network::SDN }`). | `API2/Cluster.pm` l. 44-47 |
| pmxcfs (C et Perl) | Fichiers `sdn/*.cfg` ajoutés à `$observed` et à `memdb_change_array`, en 12 commits de 2019 à 2026 (`sdn.cfg` en 2019, puis vnets, zones, controllers, subnets, ipams, dns, fabrics et route-maps jusqu'en 2026). | pve-cluster : 9c2c6bb, 1bb7107, ..., 693d113 |
| ACL et privilèges | Privilèges `SDN.Allocate` et `SDN.Audit` (2019), `SDN.Use` (2023) ; chemins `/sdn/...` dans `check_path`, en 6 commits jusqu'en 2023. | pve-access-control : 4067267, 0a06acb, 4100ba8, 4d5b093, 7b5d2ab, ... |
| État | pvestatd diffuse l'état des zones par `broadcast_node_kv("sdn", ...)`. | pve-manager : a36565ba (21/08/2019) |
| `/cluster/resources` | Section `sdn` lue par `get_node_kv("sdn")`. | afc237df (21/08/2019) |
| Interface | 25 fichiers et 1 560 lignes : `sdn/Browser.js`, des vues, `ResourceTree.js` (+4 lignes), `Workspace.js` (+1), `Utils.js`. | 9233148b (11/03/2020) |

**Bilan :** au moins 5 dépôts (pve-network, pve-manager, pve-cluster, pve-access-control, la documentation), plus de 40 commits répartis sur 7 ans. Il a fallu toucher le C de pmxcfs, le modèle d'ACL, l'API, pvestatd et l'interface.

#### « network » (13/11/2025, par Gabriel Goller et Stefan Hanreich, staff)

Ce type remplace progressivement « sdn » pour les fabrics et les zones. Il a demandé trois commits dans pve-manager :

- `1804cdf1` : la section `network` de `/cluster/resources`, avec une compatibilité qui ignore l'ancien type sdn des nœuds qui envoient déjà le nouveau ;
- `9ac04d95` : pvestatd, `update_network_status` → `broadcast_node_kv("network")` ;
- `aec28861` : l'interface, 6 fichiers et 265 lignes, dont `typeDefaults`, `treeTypeToClass` et `get_object_icon_class`.

**Bilan :** pour ajouter un type à l'arbre, le minimum est aujourd'hui **4 points dans pve-manager** (resources, pvestatd, arbre, panneau). Il faut aussi les ACL si de nouveaux chemins sont nécessaires.

#### « pool »

Le type pool existe dans l'arbre depuis avant la réorganisation de 2015 (`bac5bd13`, « rename manager5 to manager6 »). Les pools imbriqués dans l'arbre datent du 22/01/2026 (`a63866dc`). L'épisode le plus instructif est l'ajout des **membres réseau** en 9.2.34 : `API2/Pool.pm` porte un garde-fou `PVE::Cluster::assert_min_cluster_version(9, 2, 34)`, parce que « nodes without support for network pool members drop them when rewriting user.cfg » [V]. Même schéma pour l'identité des invités : « Older nodes drop the whole 'meta' property on their next write » (`GuestIdentity.pm`, `MIN_PVE_MANAGER_VERSION`) [V].

**Leçon pour nous :** ne jamais stocker nos données dans des fichiers que PVE réécrit (user.cfg, configs d'invités). Un nœud plus ancien les supprimerait sans prévenir.

#### Images OCI (9.1, 19/11/2025)

Proxmox n'a **pas** créé de nouveau type. Une image OCI est convertie en **modèle LXC** : le résultat est un CT ordinaire, avec en plus un point d'entrée, des variables d'environnement et un DHCP géré par l'hôte.

| Couche | Ce qui a été touché | Référence [V] |
|---|---|---|
| pve-container | Création depuis une archive OCI, via `PVE::RS::OCI::parse_and_extract_image`, du Rust lié à Perl. Nouvelles propriétés `env` et `entrypoint`, option réseau `host-managed`. Environ 35 commits de juin 2025 à novembre 2026. | `src/PVE/LXC/Create.pm` l. 743 ; 2aed26d (08/10/2025) |
| pve-storage | `POST storage/{storage}/oci-registry-pull` (qui appelle `skopeo copy docker://...`), modèles `.tar`. | `src/PVE/API2/Storage/Status.pm` l. 955-991 ; 7744cf2, 0d392b2 |
| pve-manager | API `query-oci-repo-tags`, dialogue de téléchargement, options d'entrypoint, option réseau. | 1b57f7b8, ffe0a4c3, 64cc29d9, 0ff828c4 |
| Rust | libpve-rs-perl (dépendance versionnée) [V] et la caisse d'analyse OCI [S, non clonée]. | pve-container : 19e7e67 |
| LXC | Prise en charge de `lxc.environment.runtime` et des hooks. | pve-container : bbd3d5e |

**Bilan :** 4 à 5 dépôts, aucun changement dans pmxcfs, les ACL, HA ou vzdump : rester dans le type LXC donne tout cela gratuitement.

Le staff a explicitement préféré cette voie à un nouveau runtime. En 2025, Thomas Lamprecht se disait « rather opposed » à Podman comme troisième runtime et préférait « integrating that into pve-container » [W] (<https://lore.proxmox.com/all/026ab4f3-d6ed-4a7f-8043-34b8a7a1b589@proxmox.com/T>). La feuille de route annonce aussi « declarative multi-guest application support based on the Compose Specification » [W, roadmap].

**Conséquence pour nous :** une partie de « Docker/Compose » pourrait un jour être couverte nativement, sous forme de CT LXC.

### Q5. Sans aucun patch ? Sinon, le plus petit patch et sa réapplication

#### Sans aucun patch

**Pour le backend : oui.** Le service à côté ne touche aucun fichier de Proxmox. Il n'utilise que l'API publique, `/etc/pve`, le canal clé-valeur et les tâches (Q6).

**Pour l'interface : oui, mais pas sur l'URL habituelle `:8006`.** Deux variantes :

- un **reverse proxy** qui injecte la balise `<script>` ;
- une **extension de navigateur**.

Sur pve1, pour un seul utilisateur, le reverse proxy est la voie « zéro patch » la plus propre (Q7).

#### Le plus petit patch possible

**Une ligne** dans `/usr/share/pve-manager/index.html.tpl` [V], insérée juste après `<script ... src="/pve2/js/pvemanagerlib.js?...">`. C'est tout : aucun fichier Perl, rien dans `pvemanagerlib.js` ni dans `proxmoxlib.js`.

Ce placement compte. Le chargeur doit s'exécuter **après** la définition des classes PVE et **avant** `Ext.onReady(... PVE.StdWorkspace)`, pour que ses surcharges soient en place quand l'arbre est créé.

La ligne de `pvemanagerlib.js` est présente sous la même forme en PVE 8 et en PVE 9 ; seuls ses paramètres `?ver=` changent [V] (diff entre `stable-8` et `master`).

#### Comment la réappliquer après chaque mise à jour

| Mécanisme | Fonctionnement | Avantages | Inconvénients | Qui l'utilise |
|---|---|---|---|---|
| `DPkg::Post-Invoke` (hook APT dans `/etc/apt/apt.conf.d/`) | Un script s'exécute après **chaque** passage de dpkg. | Simple | Ne sait pas quel paquet a changé. Ne joue qu'avec apt, pas avec un `dpkg -i` direct. A causé les pannes de ProxMorph (Nodes.pm rendu invalide, pveproxy arrêté). | ProxMorph, community-scripts (nag), pve-nag-buster [W] |
| `dpkg-divert` | Le fichier de pve-manager est installé ailleurs et c'est notre copie qui sert. | Explicite, réversible | **Un seul détournement par fichier.** Notre copie ne suit plus les évolutions du gabarit (6 changements en 2026 [V]), sauf à la regénérer à chaque mise à jour. | pve-ui-overlays (avec regénération et liste blanche) [W] |
| **Trigger dpkg sur fichier** (`interest-noawait /usr/share/pve-manager/index.html.tpl` dans un paquet `.deb` dédié) | dpkg appelle `postinst triggered` chaque fois qu'un paquet installe ce fichier. | Ciblé, natif, déclenché aussi par `dpkg -i`, et rien à faire tant que pve-manager ne change pas. | Il faut empaqueter. Le trigger passe en fin de transaction dpkg. | **PVE-mods v2**, **pve-microvm** [W] |
| Unité systemd `.path`, ou vérification au démarrage | Surveille le fichier et réapplique au besoin. | Filet de sécurité | Une pièce de plus | pve-ui-overlays (`.path`), pve-microvm (service au démarrage) [W] |

**Recommandation : un paquet `.deb` qui combine quatre éléments.**

1. **Un trigger sur fichier**, plus une unité `.path` comme filet de sécurité.
2. **Une insertion idempotente** entre deux marqueurs (`<!-- <projet>:begin -->` ... `<!-- <projet>:end -->`), ancrée sur la ligne de `pvemanagerlib.js`.
3. **Un échec fermé.** Si l'ancre est introuvable ou si le fichier ne ressemble pas au gabarit attendu, on ne fait rien : on laisse l'interface d'origine, on l'écrit dans le journal et on envoie une notification PVE.
4. **Aucun redémarrage de service** : le gabarit est relu à chaque requête [V]. pve-microvm a appris le danger à ses dépens : un `try-restart pvedaemon` lancé depuis ses hooks a tué une mise à jour apt en cours dans le terminal web (issue #20) [W].

**Si pve-ui-overlays est installé**, le paquet doit déposer un descripteur dans `overlays.d/` au lieu d'éditer le fichier, puisque pve-ui-overlays possède le détournement.

**À la désinstallation**, le paquet retire le bloc entre marqueurs.

**Pour revenir en arrière**, la méthode courante, approuvée par le staff sur le forum mais pas documentée officiellement [W], tient en deux étapes :

1. retirer les hooks ;
2. lancer `apt install --reinstall pve-manager`.

Pour contrôler le résultat, `debsums -c` ou `dpkg --verify` signalent les fichiers modifiés, mais pas les fichiers **ajoutés** (un JS déposé dans `/usr/share/pve-manager/js/` n'appartient à aucun paquet) [W].

#### Comment font PVE-mods, pve-microvm et ProxMorph, et combien de fois ils ont cassé

Source : rapport d'agent, d'après les pages GitHub et le forum lus le 19/12/2026 [W].

| Projet | Ce qu'il modifie | Méthode | Réapplication | Casses constatées |
|---|---|---|---|---|
| **PVE-mods** (Meliox, environ 2 100 étoiles, paquet v2) <https://github.com/Meliox/PVE-mods> | `PVE/API2/Nodes.pm` (capteurs, UPS : une nouvelle route d'API exige un patch de Nodes.pm), `pvemanagerlib.js` (jusqu'à 16 morceaux ; des définitions entières de `PVE.node.StatusView` et `PVE.node.Summary` commentées), `proxmoxlib.js`, **`index.html.tpl` de l'interface mobile Yew**. Il ajoute aussi ses propres fichiers JS et Perl. | `patch -F0` après un `--dry-run` aller et retour. Si un morceau échoue, tout le mod est annulé et marqué « incompatible ». | Triggers dpkg sur `/usr/share/pve-manager/js`, `/usr/share/perl5/PVE`, etc., avec réapplication **sur option** et un CI quotidien contre pve-no-subscription. | **24 issues « patch-break » entre le 16/06 et le 26/11/2026**, une toutes les 1 à 3 semaines (<https://github.com/Meliox/PVE-mods/issues?q=is%3Aissue+label%3Apatch-break>). Versions de compatibilité 2.2.2 (pve-manager 9.2.28), 2.2.3 (9.2.31), 2.2.4 (9.3.1). Le 19/12/2026, tout passe en 9.3.1. |
| **pve-microvm** (rcarmo, environ 480 étoiles) <https://github.com/rcarmo/pve-microvm> | Le type de **machine** QEMU `microvm`, et non un nouveau type d'invité : il réutilise les VMID. Il modifie `QemuServer.pm`, `Machine.pm`, `BlockJob.pm` et `Blockdev.pm`, et **insère une balise `<script>` dans `index.html.tpl`** avant `</head>`. | Ancres exactes, écritures atomiques, `flock`, manifeste SHA-256, retour arrière qui échoue fermé. | Triggers dpkg et service au démarrage. | #7 (mai 2026) : après une mise à jour de qemu-server, restauration d'une **sauvegarde périmée** de QemuServer.pm, et **toutes les VM Windows ne démarraient plus**. #20 : le redémarrage de pvedaemon a tué la mise à jour apt. #22 : échec de clonage. #19 (ouverte) : demande de RFC upstream, car « Patching qemu-server internals means tracking every PVE release ». |
| **ProxMorph** (IT-BAER, environ 660 étoiles) <https://github.com/IT-BAER/proxmorph> | Thèmes CSS. `sed` sur `proxmoxlib.js`, **insertion d'un `<script>` dans `index.html.tpl`** entre marqueurs, et en option un bloc capteurs dans `Nodes.pm`, sur la même ancre que PVE-mods. | `sed -i` et `awk` | `DPkg::Post-Invoke` (`/etc/apt/apt.conf.d/99proxmorph`) | #45 (avril 2026) et #47 (9.1.7) : le hook a rendu **Nodes.pm syntaxiquement faux, et pveproxy est tombé**, réparé par `apt install --reinstall pve-manager`. #40 (9.1.6) : thèmes absents. #57 (9.2.20) : résumé du nœud vide. 54 issues au total. |
| community-scripts, post-install (nag) | `proxmoxlib.js`, `index.html.tpl` de l'interface mobile | `sed` | `DPkg::Post-Invoke` | Un commit de rattrapage à chaque version mineure (8.4.5, 9.0, 9.1, 9.2, 9.3) ; interface web blanche après 8.4.5 (#6134). |
| PVEDiscordDark | `index.html.tpl` (`echo >>`) | — | Manuelle : « run the install command every time pve-manager is updated » | — |

**Le staff a commenté la vague de pannes de juillet 2025** (Thomas Lamprecht, 29/07/2025) [W] (<https://forum.proxmox.com/threads/blank-webui-after-update-to-8-4-5.168712/>) : « Due to auto-formatting the code now most approaches fail, as they are very brittle and have no sane failure mode ». Cette vague correspond au passage au formatage automatique que j'ai mesuré : le commit 8d1d8fc5, 325 fichiers [V].

**Leçons tirées de ces trois projets :**

- **Les cibles les plus fragiles :**
  - les gros morceaux de `pvemanagerlib.js`, qui cassent toutes les 1 à 3 semaines ;
  - les modules Perl internes, où **une erreur fait tomber l'API** ;
  - la restauration de sauvegardes périmées.
- **La cible la plus sûre :** une ligne dans `index.html.tpl`. PVE-mods ne casse jamais sur ce point, puisqu'il ne le touche pas. Chez pve-microvm et ProxMorph, les incidents viennent tous des patchs Perl, pas de la balise `<script>`.

**Remarque sur pve1.** D'après l'agent, aucun patch de PVE-mods v2 inspecté ne modifie `/usr/share/pve-manager/index.html.tpl` (il modifie celui de l'interface mobile) [W]. La modification signalée par `dpkg --verify` sur pve1 vient donc probablement d'un autre outil : ProxMorph, PVEDiscordDark, pve-microvm, pve-ui-overlays ou une édition manuelle [S]. C'est la question ouverte n° 1 (§ 6).

### Q6. Backend : routes d'API, authentification, ressources, tâches et graphiques

#### Ajouter des routes à `/api2/json` sans patcher PVE::API2 ?

- **Officiellement, non.** Les routes sont enregistrées au chargement des modules (`PVE/API2.pm`, `PVE/API2/Nodes.pm` l. 117-217) [V]. Aucune API ne permet d'en ajouter. Le staff l'a confirmé en 2026 : « Currently there is no hook to extend the GUI or add any API calls » (Dominik Csapak, 13/07/2026) [W] (<https://lore.proxmox.com/all/602291cb-edfa-4dc3-8e6c-33224de64318@proxmox.com/T/>).
- **Techniquement, oui, par un détournement.** Deux faits le rendent possible :
  - `PVE::RESTHandler::register_method` écrit dans une table globale (`$method_path_lookup`) et peut être appelé à tout moment [V] (pve-common : `src/PVE/RESTHandler.pm` l. 253-320) ;
  - le seul code tiers chargé dans pveproxy et pvedaemon est celui des plugins de stockage `PVE::Storage::Custom::*` [V].

  Un faux plugin de stockage pourrait donc, à son chargement, enregistrer `/nodes/{node}/docker/...`. Il hériterait alors de l'authentification, des permissions et du relais vers les autres nœuds, ce qui est séduisant. **À ne pas faire**, pour trois raisons :
  - c'est hors contrat, Proxmox peut le bloquer à tout moment, et notre code tournerait en root dans chaque worker de l'API [S, non testé] ;
  - avant la 9.3, un plugin de stockage défaillant empêchait **tous** les démons de démarrer. Le commit b4a6440 (16/11/2026) le dit : « Then no storage worked anymore, and no daemon or tool that uses the storage layer started » [V] ;
  - c'est exactement le genre d'extension « invasive » que le staff a refusé [W].
- **La voie raisonnable est un service à côté**, détaillé ci-dessous.

#### Authentifier l'utilisateur avec son ticket

| Élément | Constat | Référence |
|---|---|---|
| Cookie | `PVEAuthCookie=<ticket>; path=/; secure; SameSite=Lax`, sans attribut `domain` et **sans HttpOnly**. Le JS de l'interface le pose lui-même. | [V] pve-http-server : `Formatter.pm` : `create_auth_cookie` ; widget-toolkit : `Utils.js` : `setAuthData` |
| Envoi à un autre port | Les cookies ne sont pas isolés par port (RFC 6265 § 8.5), et SameSite ignore le port : le navigateur envoie donc ce cookie à `https://pve1:<notre port>`. | [S] (norme, à confirmer par le prototype) |
| En-tête alternatif | pveproxy accepte aussi le ticket dans `Authorization: PVEAuthCookie=...`. Notre JS, qui peut lire le cookie, peut faire de même. | [V] `AnyEvent.pm` l. 1677-1692 |
| Format du ticket | `PVE:<utilisateur, encodé URL>:<horodatage hexa sur 8 caractères>::<signature RSA en base64>`. Le nom d'utilisateur se lit en clair, mais il ne vaut rien tant que la signature n'est pas vérifiée. | [V] pve-common : `Ticket.pm` : `assemble_rsa_ticket` |
| Vérification | Deux options. (a) Déléguer à pveproxy : appeler `GET https://127.0.0.1:8006/api2/json/access/permissions?path=<chemin>` avec le ticket. Un ticket invalide donne 401 ; sinon on obtient les privilèges effectifs de l'utilisateur sur ce chemin. Tout utilisateur peut interroger ses propres droits. (b) Vérifier localement avec `PVE::AccessControl::verify_ticket` (clés `/etc/pve/authkey.pub` et `.old`, rotation toutes les 24 h) et `PVE::RPCEnvironment::permissions`. | [V] pve-access-control : `API2/AccessControl.pm` : `permissions` ; `AccessControl.pm` : `verify_ticket` |
| CSRF | Le jeton vaut `<horodatage hexa sur 8 caractères>:<base64(HMAC-SHA256("horodatage:utilisateur", clé))>`, avec la clé `/etc/pve/pve-www.key`. L'interface l'expose dans `Proxmox.CSRFPreventionToken`. | [V] `Ticket.pm` : `verify_csrf_prevention_token` ; `AccessControl.pm` l. 49 |

**Recommandation pour la v1.**

- L'option (a) : elle n'utilise que l'API publique, marche dans n'importe quel langage, et se met en cache 10 à 30 s par empreinte de ticket.
- Pour les requêtes qui modifient quelque chose, trois défenses cumulées :
  1. une liste blanche de l'en-tête `Origin` (les origines de l'interface PVE du cluster) ;
  2. l'obligation d'envoyer l'en-tête `CSRFPreventionToken`, ce qui force un *preflight* CORS ;
  3. la vérification HMAC de ce jeton avec `pve-www.key`.

**Piège à anticiper : le certificat.** Avec un certificat auto-signé accepté pour `:8006`, une requête XHR vers un autre port échoue sans rien afficher [S] : le navigateur garde son exception pour `:8006` seulement, ou ne propose pas de l'étendre. Trois parades :

- réutiliser le même certificat, celui d'ACME ou `pve-ssl.pem` ;
- afficher dans l'interface un lien « ouvrir une fois `https://pve1:<port>` pour accepter le certificat » ;
- utiliser le mode reverse proxy, qui garde la même origine (§ 3).

#### Faire apparaître nos objets dans `/cluster/resources`

**Impossible sans patch** (Q3). Le contournement consiste à fusionner la liste du service dans `PVE.data.ResourceStore`, côté navigateur (Q7).

Ce contournement a une conséquence : les autres clients de l'API ne verront pas nos objets. C'est le cas de pvesh, des providers Terraform et de **Proxmox Datacenter Manager**, qui lit `/cluster/resources` des « remotes ».

#### Faire apparaître nos tâches dans le journal

**Possible, et vraiment natif.** Le service exécute chaque action à travers un petit utilitaire Perl qui fait ce que font `qm` et `pct` en ligne de commande :

1. initialiser `PVE::RPCEnvironment` ;
2. appeler `set_user(<l'utilisateur réel>)` ;
3. appeler `fork_worker('<type>', '<id>', $user, $code)`.

L'UPID apparaît alors à quatre endroits :

- dans `/nodes/{node}/tasks` ;
- dans le panneau des tâches en bas de l'écran (pvestatd diffuse `active_workers` toutes les 10 s) ;
- dans le visualiseur de journal ;
- et il suit les permissions natives : le propriétaire de la tâche, ou `Sys.Audit` sur `/nodes/{node}`.

[V] `RESTEnvironment.pm` : `fork_worker`, `active_workers` ; pve-manager : `API2/Tasks.pm` l. 45, 184, 340 ; `pvestatd.pm` : `update_status`. [S] Les droits nécessaires (root) et le comportement exact de `set_user` en contexte CLI restent à valider par le prototype.

L'UI nomme nos tâches via `Proxmox.Utils.override_task_descriptions` [V]. Le type d'une tâche ne peut pas contenir `:` (format UPID).

Une seule limite : le filtre `vmid` de `/nodes/{node}/tasks` exige un VMID numérique. Pour filtrer par objet, il faudra filtrer côté client sur le champ `id`.

#### Faire apparaître nos statistiques dans les graphiques

**Pas dans le RRD de PVE** : pmxcfs n'accepte que les clés node, vm et storage (Q3).

Le service tient donc son propre historique (fichiers rrdtool sous `/var/lib/<projet>/rrd`, par exemple). Il l'expose au même format que PVE : `GET .../rrddata?timeframe=hour|day|week|month|year&cf=AVERAGE|MAX` → `{"data":[{"time":...,"cpu":...}]}`.

L'interface peut alors réutiliser telles quelles deux briques de la boîte à outils :

- `Proxmox.data.RRDStore`, qui construit son URL à partir de `rrdurl`, `timeframe` et `cf` [V] (`src/data/RRDStore.js` l. 19) ;
- `Proxmox.widget.RRDChart` [V] (`src/panel/RRDChart.js`).

Les serveurs de métriques externes configurés dans PVE (InfluxDB, Graphite) ne recevront rien, sauf si le service exporte lui-même ses données [S].

#### Cluster et multi-nœuds

Un service tourne sur chaque nœud.

- **Liste des objets, deux options.** (1) Chaque service publie un résumé de ses objets par `broadcast_node_kv("<projet>-<type>", json)` : 32 Kio par clé, en mémoire, diffusé à tout le cluster ; c'est le mécanisme même de « sdn » et « network » [V]. N'importe quel nœud lit ensuite tout le cluster par `get_node_kv`, sans appel réseau. (2) Le service local interroge ses pairs.
- **Actions.** Le service local les relaie au service du nœud propriétaire, en transmettant le ticket de l'utilisateur, que le nœud distant vérifie à nouveau. C'est le même principe que le relais de pveproxy. Les adresses des nœuds se lisent dans `/etc/pve/.members` [V] (`pmxcfs.c` l. 692).
- **Configuration.** Elle vit dans `/etc/pve/<projet>/` (répliqué), les secrets dans `/etc/pve/priv/<projet>/` (root seulement) [V], et les écritures passent par `cfs_lock_domain` [V]. Sans quorum, `/etc/pve` passe en lecture seule [V] : le service doit le signaler, pas planter.

### Q7. Interface : charger du JS proprement, et l'avenir d'ExtJS

#### Aucun crochet officiel

Plusieurs constats concordent :

- `index.html.tpl` charge une liste fixe de scripts [V] ;
- `get_index` ne propose aucune variable d'extension [V] (`pveproxy.pm` : `get_index`) ;
- les répertoires statiques sont figés (`$basedirs`, `add_dirs`) [V].

Le staff l'a redit plusieurs fois [W] :

- **Thomas Lamprecht, 2022** : « We won't add any-JS includes », avec en contre-proposition des schémas fournis par le backend, comme pour les plugins DNS ACME (<https://lists.proxmox.com/pipermail/pve-devel/2022-November/054466.html>) ;
- **Fabian Grünbichler, 2025** : « I don't think such a generic and invasive extension mechanism is acceptable for us upstream » (<https://lists.proxmox.com/pipermail/pve-devel/2025-December/077734.html>) ;
- **Dominik Csapak, 2026** : « we'd strongly prefer that vendors do not modify the stock PVE files », mais aussi « I'd personally favor a proper solution for vendor and community extensions/plugins … it'll not be available in the near future ».

#### Les façons de charger quand même notre JS

| Voie | Principe | Fichier PVE modifié | Cohabitation avec pve-mods | Remarques |
|---|---|---|---|---|
| **1 ligne dans `index.html.tpl`** | Insérer `<script src="/pve2/js/<projet>/loader.js">` juste après la ligne de `pvemanagerlib.js`, avec un marqueur et de façon idempotente. Un **trigger dpkg** sur `/usr/share/pve-manager` la réapplique après chaque mise à jour de pve-manager. | 1 ligne | Aucun conflit avec un patch de `pvemanagerlib.js`. Si un autre mod modifie déjà `index.html.tpl`, comme sur pve1, l'insertion reste ancrée sur la ligne de `pvemanagerlib.js`. | Le gabarit est relu à **chaque requête** (`Template->process` dans `get_index`) [V] : rien à redémarrer. `/pve2/js/` correspond à `/usr/share/pve-manager/js/` [V]. |
| **pve-ui-overlays** (communautaire, novembre 2026) | Un seul paquet possède la *dpkg-divert* de `index.html.tpl`. Les extensions déposent un descripteur JSON, et un trigger regénère la page, seulement pour des versions et des empreintes SHA-256 de pve-manager validées. | Le gabarit (dérouté) | C'est précisément l'objectif du projet | Version 0.1.0, un seul mainteneur, testé sur 9.2 [W] (<https://github.com/rdmitry0911/pve-ui-overlays>). À suivre, voire à adopter. |
| **Reverse proxy** (nginx, Caddy) | `sub_filter '</head>' '<script ...></script></head>'`. Le proxy sert aussi l'API du service sous `/<projet>/`. | **Aucun** | Parfaite | Même origine, donc ni CORS ni second certificat. En contrepartie, une autre URL d'accès et un composant de plus. Les consoles (websocket) demandent une configuration adaptée. |
| **Extension de navigateur ou userscript** | Injecter le script côté client. | **Aucun** | Parfaite | Par navigateur et par utilisateur : bon pour un prototype, pas pour une équipe. |
| ~~Faux fichier de langue~~ | `pve-lang-<xx>.js` est chargé si le fichier existe, avant ExtJS [V]. | — | — | Rejeté : détourne la traduction. |
| ~~Thème CSS~~ | `/pwt/themes/theme-<nom>.css`, nom validé [V]. | — | — | Rejeté : du CSS seulement. |
| ~~Remplacer `u2f-api.js`~~ | Script chargé sur chaque page [V]. | — | — | Rejeté : fragile et trompeur. |

#### Les points d'accroche à l'exécution

Ce sont des surcharges ExtJS faites en mémoire, sans modifier aucun fichier.

| Besoin | Point d'accroche | Stabilité constatée [V] |
|---|---|---|
| Ajouter nos objets à l'arbre | `PVE.data.ResourceStore` est un singleton chargé depuis `/api2/json/cluster/resources` via un proxy `proxmox`, c'est-à-dire un lecteur JSON. On injecte nos enregistrements par une fonction `transform` du lecteur, ou par un écouteur `load` prioritaire. | Le modèle `PVEResources` n'a guère bougé (39 commits sur `ResourceStore.js` depuis 2015, 2 en 2026). [S] Le mécanisme exact est à valider par le prototype. |
| Icône, libellé et tri | `PVE.tree.ResourceTree.typeDefaults[type]` (objet statique) et `getTypeOrder` (méthode). L'état « en marche » ou « arrêté » passe par des classes CSS génériques (`running`, `stopped`, `paused`, `ha-error`, ...) [V] (`ext6-pve.css` l. 110-160). | Cet objet n'a changé que pour ajouter des types (sdn en 2020, tags en 2024, network en 2025). |
| Panneau de droite | Surcharge de `PVE.StdWorkspace.setContent(comp)` : si `comp.pveSelNode.data.type` est l'un de nos types, on remplace `comp.xtype` par notre panneau générique, une sous-classe de `PVE.panel.Config`, base documentée des panneaux à onglets. | `setContent` : aucun changement de fond depuis 2016, seulement du lint et du formatage [V] (`git log -L`). |
| Menu contextuel et double-clic | Envelopper `PVE.Utils.createCmdMenu` et `openTreeConsole` **avant** la création de l'arbre, qui garde une référence à `createCmdMenu` (`ResourceTree.js` l. 559). | 3 changements fonctionnels depuis 2025 (tags, datacenter et pools en 2025-2026). |
| Vues Pool et Tags | Envelopper `getViewFilter` de `PVE.form.ViewSelector`. | Faible. |
| Tâches | `Proxmox.Utils.override_task_descriptions` | Fonction prévue pour cela. |
| Briques réutilisables | `Proxmox.widget.RRDChart` et `Proxmox.data.RRDStore`, `Proxmox.ObjectGrid`, `Proxmox.window.Edit` et `Proxmox.panel.InputPanel`, la génération de champs à partir d'un schéma de propriété ajoutée en 9.3 pour les plugins de stockage [W] (assistant `getFieldDefFromPropertySchema`), et les fichiers xterm.js servis sous `/xtermjs/` [V]. | Briques de la boîte à outils, partagées avec PBS et PMG. |

#### Pourquoi surcharger plutôt que patcher le texte

Le commit **8d1d8fc5** du 13/05/2025 (« re-format code and replace mixed tab/spaces with spaces only ») a modifié **325 fichiers de l'interface, avec 54 014 lignes ajoutées et 52 577 supprimées** [V]. Tout patch `sed` ou `diff` sur `pvemanagerlib.js` écrit pour PVE 8 a forcément échoué sur PVE 9. Une surcharge à l'exécution, qui dépend des noms de classes et de méthodes et non de la mise en forme, n'a pas été touchée.

**Fréquence des changements** (nombre de commits par fichier) [V] :

| Fichier | Total | Depuis 2024 | En 2026 |
|---|---|---|---|
| `www/index.html.tpl` | 25 | 10 | 6 |
| `www/manager6/Workspace.js` | 101 | 19 | 5 |
| `www/manager6/tree/ResourceTree.js` | 74 | 23 | 6 |
| `www/manager6/data/ResourceStore.js` | 39 | 5 | 2 |
| `www/manager6/Utils.js` | 305 | 65 | 28 |
| `PVE/API2/Cluster.pm` | 114 | 28 | 12 |
| `PVE/API2/Nodes.pm` | 267 | 64 | 27 |
| `PVE/Service/pvestatd.pm` | 71 | 20 | 7 |
| `PVE/Service/pveproxy.pm` | 75 | 19 | 6 |

`index.html.tpl` a changé 6 fois en 2026 [V] : cache, `NodeArch`, `UIVersion`, échappement du texte de consentement. Seul un patch ancré sur une ligne stable (celle de `pvemanagerlib.js`) et réappliqué automatiquement survit à ce rythme. Une copie complète du fichier (dpkg-divert sans regénération) ne survit pas.

#### Proxmox prévoit-il de remplacer ExtJS ?

**Oui, à long terme, sans date** [W] :

- **Feuille de route officielle, « Long-term strategic directions »** : « Continue the long-term migration of the main web interface from ExtJS to the Rust/Yew-based Proxmox widget toolkit » (<https://pve.proxmox.com/wiki/Roadmap>) ;
- **Thomas Lamprecht, 20/12/2024** : « On the long-term we will migrate PVE to the new rust based UI … not something that will happen soon » (<https://forum.proxmox.com/goto/post?id=731529>) ;
- **interface mobile** : déjà en Yew depuis 9.0. Le paquet `pve-yew-mobile-gui` est une dépendance, et l'ancienne interface Sencha Touch a été retirée [V] (pve-manager `debian/control` l. 97 ; `debian/changelog` l. 2580). pveproxy sert cette interface aux téléphones [V] (`get_index`, `$mobile`). **Nos objets n'y apparaîtront pas** ;
- **Proxmox Datacenter Manager** : en Rust/Yew, aucun mécanisme de plugin, et il renvoie vers l'interface de chaque remote pour la configuration complexe [W] (<https://pdm.proxmox.com/docs/roadmap.html>).

**Impact sur un SDK :**

- le **manifeste déclaratif** et le **contrat backend** survivent à un changement de framework ;
- le **chargeur ExtJS** sera à réécrire, ou disparaîtra si une API upstream arrive ;
- la **porte de sortie en JS** est la partie qui casserait : il faut la limiter à des iframes, indépendantes du framework ;
- c'est l'erreur de Lens : son écosystème d'extensions est mort à la réécriture de l'hôte [W] (rapport de l'agent, § 11).

### Q8. Licence AGPL-3.0

*Analyse technique, pas un avis juridique.*

**Faits** [V] :

- pve-manager, la boîte à outils, pve-storage, pve-common, pve-cluster et pve-access-control sont en **AGPL-3+** (fichiers `debian/copyright`) ;
- ExtJS vient du paquet `libjs-extjs` (>= 7.0.0), sous GPL-3 selon Sencha [S, `copyright` non relu].

| Élément | Œuvre dérivée ? | Conséquence |
|---|---|---|
| **Patch d'une ligne de `index.html.tpl`** | Oui, une modification d'une œuvre AGPL. | Le script qui l'applique et le patch doivent être sous AGPL-3+, ou une licence compatible. Modifier sa propre copie pour soi est libre. L'**article 13** impose d'offrir le code source aux utilisateurs qui interagissent à distance avec la version modifiée : sur pve1, utilisé seul ou en famille, un lien vers le dépôt public dans l'interface (« À propos ») suffit. |
| **JS injecté qui étend des classes ExtJS et PVE** (`Ext.define({override: ...})`) | Très probablement, au sens de la FSF : même page, mêmes structures de données, appels directs. | Publier le chargeur sous **AGPL-3.0-or-later**, la solution la plus simple et la plus sûre. |
| **Manifestes de plugins** (JSON) | Non : ce sont des données. | Licence libre au choix. |
| **Service à côté** qui parle à l'API PVE en HTTP | Non : communication « à distance d'un bras », comme le dit la FAQ GPL sur les programmes qui communiquent par sockets ou en ligne de commande. | Licence libre au choix, par exemple Apache-2.0 comme ce dépôt. |
| **Utilitaire Perl** qui charge `PVE::RPCEnvironment` et `PVE::AccessControl` dans son processus | Oui (liaison dans le même processus). | Le garder **petit et séparé**, sous AGPL-3+. |
| **Plugins tiers exécutables** (contrat JSON sur stdin et stdout) | Non : programmes indépendants, comme les providers GARM. | Licence au choix de l'auteur, propriétaire comprise. |
| **Plugins tiers avec JS dans la page** (porte de sortie) | Comme le chargeur. | Exiger une licence compatible AGPL, ou passer par une iframe : document séparé, licence libre. |
| **Marque** | « Proxmox » est une marque de Proxmox Server Solutions GmbH [S, politique de marque non relue]. | Ne pas l'utiliser dans le nom ni le logo du projet. Écrire « pour Proxmox VE ». |

### Q9. Ce qui existe ailleurs, et ce qu'on peut reprendre

*Source : rapport d'agent d'après la documentation officielle de chaque produit, et pour GARM, Cockpit, Headlamp et go-plugin, d'après leur code source [W]. Le contrat GARM a en plus été vérifié dans `garm-provider-common` v0.1.11, la version que ce dépôt utilise (`execution/common/commands.go`) [V].*

| Produit | Mécanisme d'extension | Isolation | Authentification et droits | À reprendre | À éviter |
|---|---|---|---|---|---|
| **GARM** (providers externes) | Exécutable appelé avec `GARM_COMMAND` (`CreateInstance`, `DeleteInstance`, `GetInstance`, `ListInstances`, `StartInstance`, `StopInstance`, `RemoveAllInstances`, `GetVersion`, plus en v0.1.1 `GetSupportedInterfaceVersions`, `ValidatePoolInfo`, `GetConfigJSONSchema`, `GetExtraSpecsJSONSchema`). Entrée JSON sur stdin pour Create, sortie JSON sur stdout. | Processus séparé, environnement nettoyé | Le cœur s'en charge ; le provider ne voit pas l'utilisateur. | Exec, variables d'environnement et JSON ; version de l'interface ; schéma JSON de la config ; code de sortie « NotFound » (30) ; suppression idempotente ; délais. | La doc et le code divergent (« Start » au lieu de `StartInstance`). Un exec ponctuel ne sait pas diffuser en continu (logs, console). |
| **oVirt** (UI plugins) | Descripteur JSON et page HTML dans une iframe cachée ; `api.addDetailPlace`, boutons, événements de sélection. | iframe ; un plugin qui plante est mis hors service | Jeton SSO de l'utilisateur passé au plugin | Surcharge par l'administrateur dans `/etc`, mise hors service d'un plugin défaillant, jeton de l'utilisateur. | Une API nommée d'après les widgets (`addMainTab`), qui a cassé à la refonte de l'UI. |
| **Cockpit** | Un dossier par paquet avec `manifest.json` (menu, `conditions`, `requires`) ; chaque page est une iframe qui parle au pont (`cockpit-bridge`). | iframe, CSP stricte | PAM ; le pont tourne avec les droits de l'utilisateur | `conditions` (n'afficher un type que si son backend existe), `requires`, surcharges dans `/etc`. cockpit-podman parle directement au socket de Podman. | Le modèle mono-hôte. |
| **vSphere Client** (remote plugins) | `plugin.json` organisé par **type d'objet** (`objects.VirtualMachine.summary/monitor/configure/menu`) ; éléments `dynamic` filtrés par un `dynamicUri`. Plugins locaux abandonnés en 9.0. | iframe, `postMessage` ; backend derrière le proxy de vCenter | Session de l'utilisateur déléguée | Manifeste par type d'objet ; filtrage dynamique ; délégation de session. C'est le précédent le plus proche de « aucun patch : iframe, proxy et manifeste ». | Un serveur par plugin, trop lourd pour un homelab. Pas de nouveaux types d'inventaire. |
| **OpenStack Horizon** | Fichiers `enabled/_NN_*.py` (dashboard, panel, `EXTRA_TABS`). | Aucune (Django dans le même processus) | Permissions par panneau | Fichiers déposés et ordonnés, avec `DISABLED` ou `REMOVE`. | Le code dans le même processus. |
| **Grafana** | `plugin.json` (`includes`, `routes`, `roles`, `extensions`) ; backend en sous-processus gRPC (go-plugin). | Processus pour le backend ; **même contexte JS** pour le frontend (le bac à sable a été abandonné en 13.3) | `PluginContext.User` à chaque appel | Verbes standards (ressource, santé, métriques) ; identité de l'utilisateur à chaque appel ; « déclarer avant d'utiliser » ; dépendance semver sur l'hôte. | Compter sur un bac à sable JS dans la page : il a échoué. |
| **Backstage** | Arbre d'extensions (`attachTo`), blueprints `EntityContent` (un onglet) et `EntityCard` ; nouveaux *kinds* via le catalogue. | Compilé dans l'application | Backend de permissions central | Modèle d'entité générique (kind, metadata, spec) avec onglets et cartes filtrés par *kind* : c'est exactement « un type et ses onglets ». | Assemblage au moment du build. |
| **Portainer** | Extensions supprimées en CE 2.0 ; modèles d'applications déclaratifs (conteneur, swarm, compose). | — | — | Catalogues déclaratifs. | Des extensions contrôlées par un éditeur, mortes avec un changement de licence. |
| **Rancher** (UI Extensions v2) | Bibliothèque Vue empaquetée en chart Helm ; `addTab`, `addPanel`, `addAction`, `addTableColumn` selon un `LocationConfig`. | Même contexte JS | RBAC Kubernetes | Placement par type et par ressource ; vues génériques pour tout type. | Couplage à la version du shell. |
| **Headlamp** (Kubernetes) | `main.js` dans un dossier de plugins ; `registerDetailsViewSection`, `registerSidebarEntry`, `registerKindIcon`, `registerResourceTableColumnsProcessor`... | Même page (pas un vrai bac à sable) | Proxy backend, RBAC k8s | Fonctions `register*` indexées par *kind* ; **un plugin incompatible est ignoré, pas exécuté**. | — |
| **Lens** | `kubeObjectDetailItems`, `clusterPages`... | Électron | — | — | **L'écosystème est mort à la réécriture de l'hôte** [W, non confirmé officiellement]. |
| **OpenShift console** (dynamic plugins) | `console-extensions.json` déclaratif (`type` et `properties`), avec `$codeRef` comme porte de sortie ; actifs servis via `/api/plugins/<nom>`. | Module Federation | Celle de la console | **Le meilleur modèle « déclaratif, avec une porte de sortie pour le code »** ; actifs servis par l'hôte sous la même origine. | — |
| **CRD `additionalPrinterColumns`** | Colonnes `{name, type, jsonPath, priority, format}` déclarées côté serveur. | — | — | Modèle pour les colonnes et les champs du résumé. | — |
| **go-plugin / Terraform** | Sous-processus gRPC, poignée de main sur stdout, version du protocole majeur et mineur (mineur = ajouts seulement). | Processus | — | Version du protocole, isolation des plantages. | — |

**Ce qu'on retient pour le SDK.**

1. **Le déclaratif d'abord.** Un manifeste organisé par type (vSphere, Backstage), des colonnes à la `additionalPrinterColumns`, des formulaires générés depuis un JSON Schema. C'est aussi ce que Proxmox a choisi en 9.3 pour le stockage. La porte de sortie est une **iframe** (oVirt, vSphere, Cockpit), pas du JS dans la page.
2. **Le backend en processus séparé.** Exec à la GARM pour le cycle de vie, plus un canal long (flux sur stdout, ou HTTP sur socket Unix) pour les logs, la console et les événements.
3. **L'identité de l'utilisateur dans chaque appel**, et une vérification **côté serveur**. Les contrôles faits dans l'UI ne sont que de l'affichage (Cockpit, Backstage).
4. **Des surcharges administrateur dans `/etc`**, séparées du paquet (oVirt, Cockpit, Horizon).
5. **Une vérification de compatibilité.** Les champs `requires` sont en semver, et un plugin incompatible est **ignoré** au lieu de casser l'interface (Headlamp, Cockpit, Grafana).
6. **Un contrat indépendant du framework de l'UI.** Leçon de Lens, et de la migration annoncée de PVE vers Yew.

---

## 3. Comparaison des architectures et recommandation

### A. Patchs de pve-manager (et d'autres paquets), réappliqués après chaque mise à jour

- **Ce qu'on peut afficher :** tout, et nativement. Nos objets dans `/cluster/resources` (donc aussi dans pvesh et PDM), des routes `/nodes/{node}/<type>` et des panneaux. Il faudrait en plus patcher pve-access-control pour de nouveaux privilèges et chemins, et recompiler pmxcfs pour entrer dans la vmlist (**à exclure**).
- **Authentification et permissions :** natives.
- **Cluster :** natif si **tous** les nœuds ont exactement la même version du patch. Pendant une mise à jour progressive, les données inconnues risquent d'être perdues (cas des membres de pool et de `meta`, Q4).
- **Mises à jour :** le pire cas.
  - Les patchs de `pvemanagerlib.js` cassent toutes les 1 à 3 semaines (PVE-mods, 24 fois en 5 mois).
  - Une erreur dans un patch Perl fait tomber l'API (ProxMorph #45 et #47).
  - Une sauvegarde périmée a cassé toutes les VM Windows (pve-microvm #7).
  - Un reformatage casse tout d'un coup (8d1d8fc5).
- **Sécurité :** notre code s'exécute en root dans pvedaemon et pveproxy.
- **Effort :** démarrage modéré, entretien **élevé et permanent** (CI quotidien, une version par mise à jour de PVE).
- **Risques :** élevés. C'est exactement ce que le staff qualifie de « brittle with no sane failure mode ».

### B. Aucun patch (ou une seule ligne) : un service à côté et un petit JS injecté, objets hors des VMID

- **Arbre :** nos objets sous leur nœud, ou sous « Datacenter », avec icône, état, tags et menu contextuel. Ils sont injectés dans le store côté navigateur.
- **Panneau de droite :** onglets entièrement définis par le manifeste (résumé, config, logs, console, graphiques, tables, tâches, iframe).
- **Tâches :** natives, dans le journal des tâches.
- **Ce qu'on n'aura pas :** la présence dans l'API `/cluster/resources` (pvesh, PDM, interface mobile Yew), HA, vzdump, réplication, migration, pare-feu et ACL par objet.
- **Authentification et permissions :** le ticket PVE de l'utilisateur, vérifié par l'API (`/access/permissions`). Les droits se projettent sur des chemins et privilèges existants (§ 4.4). Pas d'ACL par objet, mais on a l'équivalent par pool, que le service gère.
- **Cluster :** un service par nœud, diffusion par le canal clé-valeur de pmxcfs, relais des actions vers le nœud propriétaire. La configuration vit dans `/etc/pve/<projet>/`.
- **Mises à jour :**
  - le backend ne risque rien, puisqu'il ne dépend que de l'API publique et du format UPID, stable ;
  - l'interface a deux points sensibles : une ligne réappliquée par un trigger dpkg (risque faible), et 4 ou 5 surcharges ExtJS (risque modéré, mais un échec reste **contenu** : le chargeur se désactive et l'interface d'origine reste intacte).
- **Sécurité :** un nouveau service exposé sur le réseau (TLS, CORS, CSRF, vérification du ticket). L'accès au socket Docker équivaut à root. Les plugins sont des exécutables tiers ; ce qu'ils renvoient n'est pas fiable et doit être échappé.
- **Effort :** moyen au départ (le SDK), faible à moyen ensuite.
- **Risques :** moyens à faibles.

### C. Une interface séparée qui s'appuie sur l'API Proxmox (comme PDM)

- **Ce qu'on peut afficher :** tout ce qu'on veut, mais **dans une autre interface**. On peut y reconstruire un arbre qui mélange les objets PVE (lus par l'API) et ceux des plugins, et renvoyer vers l'interface PVE pour les VM (liens profonds `#v1:0:=qemu%2F100:...`). Ce n'est pas ce qui est demandé (« à côté des VM et des CT »).
- **Authentification :** soit reconstruire la connexion (avec la double authentification, les realms et OpenID : complexe), soit passer par l'API de ticket de PVE, soit utiliser des jetons d'API (on perd alors les droits par utilisateur).
- **Cluster :** comme B.
- **Mises à jour :** aucun risque, uniquement l'API publique versionnée.
- **Sécurité :** comme B, plus la gestion de la connexion.
- **Effort :** élevé pour une interface complète, faible si on se limite aux objets des plugins.
- **Risques techniques :** faibles. **Risque produit :** une double interface.
- **Remarque :** le backend de B peut **aussi** servir une interface autonome minimale, utile comme repli si le chargeur est désactivé après une mise à jour, et comme banc de test. B contient donc un « C allégé » sans coût supplémentaire.

### D. Une contribution upstream : proposer une API de plugins aux développeurs de Proxmox

- **Ce qu'on peut afficher :** tout, nativement, y compris dans l'API, à terme dans l'interface mobile et dans PDM.
- **Authentification et permissions :** natives. De nouveaux privilèges et chemins deviennent possibles si Proxmox les accepte.
- **Cluster et mises à jour :** à la charge de Proxmox.
- **Sécurité :** relue par Proxmox.
- **Effort :** élevé et long (des mois, voire des années), avec un résultat **incertain**. Le staff a refusé quatre fois un mécanisme générique (2011, 2022, 2025, 2026). Mais Dominik Csapak écrit en 2026 « I'd personally favor a proper solution for vendor and community extensions/plugins », et Proxmox vient de livrer, pour le stockage, l'approche par schéma que Thomas Lamprecht suggérait dès 2022 [W].
- **Ce qui a une chance d'être accepté :** une proposition **étroite et déclarative** sur le modèle de `/plugins/storage`. Par exemple, des « fournisseurs de ressources externes » qui publient des métadonnées (type, schéma, état, actions) et un panneau générique côté PVE, **sans aucun JS tiers**.
- **Ce qui sera refusé :** « charger du JS ou du Perl arbitraire ». Un type Docker en particulier : le staff a dit en 2025 qu'il ne voulait pas encourager cet usage (§ 4.6). Une proposition upstream devra parler de types génériques, avec par exemple IPMI ou Kubernetes comme démonstration, pas de Docker.
- **Formalités :** les contributions passent par le CLA de Proxmox [S, non relu] et par des patchs envoyés sur la liste pve-devel.

### Synthèse

| Critère | A. Patchs | B. Service + JS | C. UI séparée | D. Upstream |
|---|---|---|---|---|
| Objets dans l'arbre PVE | ✅ natif | ✅ injecté | ❌ (autre UI) | ✅ natif |
| Onglets définis par le plugin | ✅ | ✅ | ✅ | ✅ (si accepté) |
| Présence dans l'API, PDM, mobile | ✅ | ❌ | ❌ | ✅ |
| Tâches dans le journal PVE | ✅ | ✅ | ✅ (via utilitaire) | ✅ |
| ACL par objet | ⚠️ (patch des ACL) | ⚠️ via pools | ⚠️ via pools | ✅ |
| Cluster | ⚠️ versions mixtes | ✅ | ✅ | ✅ |
| Robustesse aux mises à jour | ❌ | ✅ / ⚠️ (UI) | ✅ | ✅ |
| Fichiers PVE modifiés | nombreux | 0 ou 1 ligne | 0 | 0 |
| Effort initial | moyen | moyen | élevé | élevé et incertain |
| Effort d'entretien | élevé | faible à moyen | faible | nul une fois accepté |
| Délai | semaines | semaines à mois | mois | mois à années |

### Recommandation

**Faire B maintenant, conçu pour pouvoir glisser vers D.**

1. **Contrats indépendants de l'UI.** Le manifeste et le contrat backend ne doivent rien savoir d'ExtJS. Le chargeur ExtJS n'est qu'un moteur de rendu parmi d'autres.
2. **Un mode autonome (« C allégé »)**, servi par le même service, comme repli et comme banc de test.
3. **Une proposition upstream après le prototype**, quand il y aura une démonstration : une RFC courte sur pve-devel, calquée sur `/plugins/storage` de la 9.3, qui demande seulement un point d'entrée déclaratif.
4. **Pas de A**, en dehors de la ligne de chargement.

---

## 4. Ébauche de SDK (architecture B)

*Nom de travail : `xguest` (« extra guests »). Il n'a qu'un rôle de repère dans ce document : choisir le vrai nom est une décision (§ 6.3). Rien n'est implémenté ; tout ce qui suit est une proposition à discuter.*

### 4.1 Vue d'ensemble

```mermaid
flowchart TB
  subgraph Navigateur[Navigateur : interface PVE sur :8006]
    L[loader.js AGPL<br/>chargé après pvemanagerlib.js]
    L -->|transform du lecteur| RS[PVE.data.ResourceStore]
    L -->|typeDefaults, setContent,<br/>createCmdMenu| UI[Arbre et panneaux PVE]
    L --> GP[XG.panel.Config<br/>rendu générique des onglets]
  end
  subgraph Noeud[Chaque nœud]
    D[xguestd, Go<br/>API HTTPS sur un port dédié]
    D -->|vérifie le ticket :<br/>GET /access/permissions| PX[pveproxy :8006]
    D -->|tâches UPID| T[xguest-pve, Perl AGPL<br/>fork_worker, broadcast_node_kv]
    D -->|exec, JSON| P1[plugins/docker/provider]
    D -->|exec ou serve, socket Unix| P2[plugins/k8s/provider]
    D --> M[(/var/lib/xguest/rrd)]
    D --> C[(/etc/pve/xguest/*.cfg<br/>/etc/pve/priv/xguest/)]
    T --> KV[(pmxcfs : kv/xguest-*)]
  end
  GP -->|HTTPS + cookie PVEAuthCookie<br/>+ CSRFPreventionToken| D
  D <-->|relais vers le nœud propriétaire| D2[xguestd des autres nœuds]
```

| Pièce | Rôle | Langage et licence proposés |
|---|---|---|
| `xguestd` | Charge les plugins, vérifie l'authentification et les droits, garde un cache des listes, conserve les métriques, fait le pont websocket des consoles, relaie entre nœuds, sert le chargeur et l'interface autonome. | **Go** : binaire unique, mêmes outils que ce dépôt, bibliothèques Docker et Kubernetes, PTY et websocket. Licence Apache-2.0. |
| `xguest-pve` | Petit utilitaire Perl : créer une tâche (`fork_worker`), diffuser l'état (`broadcast_node_kv`), prendre un verrou (`cfs_lock_domain`). | Perl, **AGPL-3+**, car il charge des modules PVE dans son processus. |
| `loader.js` et le moteur de rendu | Les surcharges ExtJS (§ 4.5) et le rendu des onglets à partir du manifeste. | JS, **AGPL-3+** |
| Plugins | Un dossier par plugin : `manifest.json`, un exécutable `provider`, `icons/` et, en option, `ui/` pour les iframes. | Langage et licence libres |
| Paquets | `xguest` (service, chargeur, trigger) et un paquet par plugin (`xguest-plugin-docker`, ...). | `.deb` |

**Emplacements :**

- plugins installés : `/usr/lib/xguest/plugins/<id>/` ;
- surcharges administrateur : `/etc/xguest/plugins.d/<id>.json` (activer ou désactiver, ordre, options locales) ;
- configuration de cluster : `/etc/pve/xguest/` ;
- secrets : `/etc/pve/priv/xguest/`.

### 4.2 Le manifeste d'un type

Le format est du JSON, validé par un JSON Schema publié avec le SDK. Les champs du schéma reprennent **les mêmes indices que les plugins de stockage de la 9.3** (`title`, `x-advanced`, `x-hidden`, `sensitive`, `display-name`). Une éventuelle proposition upstream restera ainsi cohérente.

Exemple pour le plugin Docker (extrait) :

```json
{
  "manifestVersion": 1,
  "plugin": { "id": "docker", "version": "0.1.0", "display-name": "Docker",
              "requires": { "xguest": ">=1.0 <2", "pve-manager": ">=9.2" },
              "interfaceVersions": ["1"] },
  "endpoint": {
    "title": "Hôte Docker",
    "scope": ["node", "guest", "cluster"],
    "schema": {
      "url":      { "type": "string", "title": "Adresse (unix://, ssh://, tcp://)" },
      "guest":    { "type": "integer", "title": "VM ou CT qui héberge Docker", "optional": 1 },
      "tls-ca":   { "type": "string", "multiline": 1, "x-advanced": 1, "optional": 1 },
      "tls-key":  { "type": "string", "multiline": 1, "sensitive": 1, "optional": 1 }
    },
    "privilege": "Sys.Modify"
  },
  "kinds": [
    {
      "kind": "container",
      "label": { "singular": "Conteneur Docker", "plural": "Conteneurs Docker" },
      "icon": { "svg": "icons/container.svg", "fallback": "fa fa-cube" },
      "tree": { "show": "opt-in", "order": 1.2 },
      "statuses": {
        "running":    { "class": "running" },
        "paused":     { "class": "paused" },
        "restarting": { "class": "running", "lock": "restarting" },
        "exited":     { "class": "stopped" },
        "created":    { "class": "stopped" },
        "dead":       { "class": "stopped", "ha": "error" }
      },
      "fields": [
        { "name": "image",   "title": "Image",  "type": "string" },
        { "name": "ports",   "title": "Ports",  "type": "string", "priority": 1 },
        { "name": "health",  "title": "Santé",  "type": "string" },
        { "name": "stack",   "title": "Stack",  "type": "string", "link": "stack" },
        { "name": "created", "title": "Créé le","type": "date",   "priority": 1 }
      ],
      "metrics": {
        "interval": 15,
        "series": {
          "cpu":    { "title": "CPU",       "unit": "fraction" },
          "mem":    { "title": "Mémoire",   "unit": "bytes" },
          "maxmem": { "title": "Limite",    "unit": "bytes" },
          "netin":  { "title": "Réseau entrant", "unit": "bytes", "rrd": "DERIVE" },
          "netout": { "title": "Réseau sortant", "unit": "bytes", "rrd": "DERIVE" }
        }
      },
      "actions": [
        { "id": "start",   "label": "Démarrer",   "icon": "fa fa-play",  "privilege": "VM.PowerMgmt",
          "when": { "status": ["exited", "created"] }, "task": true },
        { "id": "stop",    "label": "Arrêter",    "icon": "fa fa-stop",  "privilege": "VM.PowerMgmt",
          "when": { "status": ["running", "paused", "restarting"] }, "task": true,
          "confirm": "Arrêter {name} ?" },
        { "id": "restart", "label": "Redémarrer", "icon": "fa fa-refresh", "privilege": "VM.PowerMgmt",
          "when": { "status": ["running"] }, "task": true },
        { "id": "remove",  "label": "Supprimer",  "icon": "fa fa-trash", "privilege": "VM.Allocate",
          "dangerous": true, "confirm": { "typeName": true }, "task": true,
          "params": { "volumes": { "type": "boolean", "title": "Supprimer aussi les volumes anonymes", "default": 0 } } }
      ],
      "config": { "source": "get", "editable": false },
      "tabs": [
        { "id": "summary", "kind": "summary", "title": "Résumé",
          "cards": [ { "kind": "status" },
                     { "kind": "fields", "fields": ["image", "ports", "health", "stack", "created"] },
                     { "kind": "chart", "series": ["cpu"] },
                     { "kind": "chart", "series": ["mem", "maxmem"] },
                     { "kind": "notes" } ] },
        { "id": "logs",    "kind": "logs",    "title": "Journaux", "follow": true, "privilege": "VM.Audit" },
        { "id": "console", "kind": "console", "title": "Console", "privilege": "VM.Console",
          "when": { "status": ["running"] }, "shells": ["/bin/bash", "/bin/sh"] },
        { "id": "charts",  "kind": "charts",  "title": "Graphiques", "series": ["cpu", "mem", "netin", "netout"] },
        { "id": "inspect", "kind": "json",    "title": "Inspect", "privilege": "VM.Audit" },
        { "id": "tasks",   "kind": "tasks",   "title": "Historique des tâches" }
      ]
    },
    {
      "kind": "stack",
      "label": { "singular": "Stack Compose", "plural": "Stacks Compose" },
      "icon": { "svg": "icons/stack.svg", "fallback": "fa fa-cubes" },
      "tree": { "show": true, "order": 1.1 },
      "actions": [ { "id": "up",   "label": "Déployer (up -d)", "privilege": "VM.PowerMgmt", "task": true },
                   { "id": "down", "label": "Arrêter (down)",   "privilege": "VM.PowerMgmt", "task": true,
                     "confirm": "Arrêter la stack {name} ?" },
                   { "id": "pull", "label": "Mettre à jour les images", "privilege": "VM.Config.Options", "task": true } ],
      "tabs": [
        { "id": "summary",    "kind": "summary", "cards": [ { "kind": "status" }, { "kind": "fields", "fields": ["project", "files"] } ] },
        { "id": "containers", "kind": "table",   "title": "Conteneurs",
          "resource": "container", "filter": { "stack": "{name}" },
          "columns": ["name", "status", "image", "ports", "health"], "rowActions": ["start", "stop", "restart"] },
        { "id": "compose",    "kind": "config",  "title": "compose.yaml", "field": "compose", "editor": "text",
          "editable": true, "privilege": "VM.Config.Options" },
        { "id": "logs",       "kind": "logs",    "follow": true }
      ]
    }
  ]
}
```

Règles du manifeste :

- `status` doit être l'une des clés de `statuses`. La `class` choisit une classe CSS existante de PVE (`running`, `stopped`, `paused`), et `ha` ou `lock` ajoutent les pastilles prévues par PVE [V] (`ext6-pve.css`).
- `privilege` doit nommer **un privilège PVE existant** (§ 4.4). Le service refuse un manifeste qui en invente un.
- Les chaînes du manifeste et des données sont **non fiables**. Le moteur de rendu les échappe toujours (`Ext.htmlEncode`). Les icônes sont des fichiers SVG servis par le service, jamais du HTML.
- Font Awesome 4.7, livré par Debian (`fonts-font-awesome`, dépendance de pve-manager [V]), n'a pas d'icône Docker [S]. D'où les SVG fournis par le plugin.

### 4.3 Le contrat backend

#### Exécutable, service HTTP ou module Perl ?

| Option | Pour | Contre | Verdict |
|---|---|---|---|
| **Exécutable** (à la GARM) : `provider <opération>`, JSON sur stdin et stdout | N'importe quel langage, même un script shell ; sans état ; un plantage reste isolé ; facile à tester (`echo '{}' \| provider list`) ; modèle connu de ce dépôt. | Un processus par appel ; rien en continu par défaut. | **Par défaut.** |
| **Service HTTP sur socket Unix** (`provider serve --socket ...`, mêmes opérations sur `POST /v1/<op>`) | Caches, connexions persistantes, *watch* Kubernetes et événements Docker, flux. | Plus lourd à écrire ; supervision nécessaire. | **En option**, pour les gros plugins (Kubernetes). |
| **Module Perl** chargé dans PVE | Accès direct aux bibliothèques PVE. | Perl seulement ; tourne en root dans les démons PVE ; une erreur casse l'API (ProxMorph #45, plugins de stockage avant b4a6440) ; couplé aux internes. | **Non.** |

Les flux (logs en continu, console, événements) passent par le même exécutable. Le service lance `provider logs --follow` ou `provider console` et relie leur stdin et stdout au websocket ; pour la console, il leur attribue un PTY. C'est exactement ce que fait termproxy pour les consoles PVE. Un plugin minimal n'a donc besoin ni de serveur ni de websocket.

#### Les opérations

| Opération | Entrée (stdin, JSON) | Sortie (stdout) | Appelée par | Obligatoire |
|---|---|---|---|---|
| `describe` | — | `{ "interfaceVersions": ["1"], "kinds": [...] }` (doit correspondre au manifeste) | Le service, au démarrage | Oui |
| `validate-endpoint` | `{ "endpoint": {...} }` | `{ "ok": true }` ou une erreur | Ajout ou modification d'un endpoint | Oui |
| `list` | `{ "endpoint": {...}, "kinds": ["container", "stack"] }` | `[ { "kind", "id", "name", "status", "fields": {...}, "parent"?, "uptime"? } ]` | Le service, toutes les 10 s, plus sur événement | Oui |
| `get` | `{ "endpoint", "kind", "id" }` | Objet détaillé, avec `raw` pour l'onglet Inspect | Ouverture d'un panneau | Oui |
| `metrics` | `{ "endpoint", "kind", "ids": [...] }` | `{ "<id>": { "cpu": 0.12, "mem": ... } }` | Le service, à l'intervalle du manifeste | Si `metrics` |
| `action` | `{ "endpoint", "kind", "id", "action", "params" }` | Lignes de progression libres (vers le journal de la tâche) ; code de sortie 0 en cas de succès | Une tâche UPID | Si `actions` |
| `create` / `delete` | `{ "endpoint", "kind", "params" }` / `{ ..., "id" }` | Objet créé / rien | Une tâche UPID ; `delete` est **idempotent** | Si déclarés |
| `get-config` / `set-config` | `{ ..., "id" }` / `{ ..., "id", "config", "digest" }` | `{ "config": {...}, "digest": "..." }` | Onglet config | Si `editable` |
| `logs` | `{ ..., "id", "since"?, "tail"?, "follow": bool }` | Lignes de texte, en continu si `follow` | Onglet journaux | Si onglet `logs` |
| `console` | `{ ..., "id", "shell", "cols", "rows" }` | Flux brut, interactif, sur un PTY | Onglet console | Si onglet `console` |
| `events` | `{ "endpoint" }` | Lignes JSON `{ "kind", "id", "change" }`, en continu | Le service, pour invalider son cache | Facultatif |

#### Conventions

- **Environnement nettoyé**, comme chez GARM. Le service fournit :
  - `XG_INTERFACE_VERSION` ;
  - `XG_COMMAND` (en plus de l'argument) ;
  - `XG_NODE` ;
  - `XG_SECRETS_DIR`, un dossier temporaire en `0700` qui contient les secrets de l'endpoint ;
  - `XG_TASK_UPID` pendant une tâche ;
  - `XG_USER`, qui sert **à l'audit seulement** : l'autorisation est faite par le service, jamais par le plugin.
- **Codes de sortie** :

  | Code | Sens |
  |---|---|
  | 0 | succès |
  | 1 | erreur |
  | 30 | introuvable (comme GARM) |
  | 31 | conflit, c'est-à-dire un `digest` différent |
  | 32 | opération non prise en charge |
  | 33 | endpoint injoignable |

  En cas d'erreur, la sortie standard porte `{ "error": { "code", "message" } }`.
- **Délais** fixés par opération, par exemple `list` 10 s, `action` 10 min, console sans limite. Un dépassement tue le groupe de processus.
- **Versions** : `interfaceVersions` est négocié au démarrage. Les versions mineures n'ajoutent que des champs facultatifs ; un plugin incompatible est **ignoré**, avec un avertissement dans l'interface.

### 4.4 Identifiants, tags, pools, permissions, multi-nœuds

**Identifiants : ne pas partager l'espace des VMID.** Quatre raisons :

- la vmlist ne peut pas les enregistrer (Q3), donc `nextid` donnerait le même numéro à une nouvelle VM ;
- `/vms/<id>` appliquerait les ACL des VM ;
- les pods Kubernetes épuiseraient la plage de numéros ;
- cela empêcherait une intégration upstream propre.

Format proposé, qui suit la convention des ressources « sdn » et « network » (`network/<node>/<type>/<id>`) [V] :

- `id` dans le store : `xg/<plugin>/<endpoint>/<kind>/<objet>`, par exemple `xg/docker/vm105/container/web` ;
- `uid` : 20 caractères en base32 minuscule, **même format que `PVE::GuestIdentity`** [V]. Il est attribué par le service, stable même si l'objet est renommé, et sert aux notes, tags et pools ;
- `name` : le nom affiché. Il n'y a pas de `vmid`, donc l'arbre affiche le nom seul (`ResourceTree.js` ne montre « nom (VMID) » que si `vmid` est numérique) [V].

**Tags.**

- Ils sont conservés dans `/etc/pve/xguest/objects.cfg` (clé : `uid`), avec la même syntaxe que PVE (séparateur `;`).
- Ils s'affichent par `PVE.Utils.renderTags`, avec le style défini dans datacenter.cfg [V].
- La modification demande `VM.Config.Options`. Le service applique aussi les règles `registered-tags` et `user-tag-access` en relisant datacenter.cfg [S].

**Pools.**

- Le pool d'un objet est conservé par le service, dans le même fichier. **user.cfg n'est jamais écrit** (leçon de Q4).
- Le service vérifie que le pool existe dans user.cfg, en lecture seule.
- La vue Pool affiche ces objets grâce à l'enveloppe de `getViewFilter`.

**Permissions.**

Chemin d'ACL d'un objet : `/pool/<pool>` s'il est dans un pool ; sinon `/nodes/<node>` pour un endpoint rattaché à un nœud ou à un invité ; sinon `/` pour un endpoint de cluster.

Correspondance par défaut, que le manifeste peut changer action par action :

| Ce que fait l'utilisateur | Privilège demandé | Pourquoi ce choix |
|---|---|---|
| Voir l'objet, ses graphiques et ses journaux | `VM.Audit` | Même sens que pour une VM. `PVEAuditor` sur `/` suffit. |
| Démarrer, arrêter, redémarrer | `VM.PowerMgmt` | `PVEVMUser` sur un pool donne ce droit aux VM **et** aux conteneurs du pool. |
| Console, exec | `VM.Console` | |
| Modifier la config, les tags, la stack | `VM.Config.Options` | |
| Créer, supprimer | `VM.Allocate` | |
| Gérer les endpoints (ajouter un hôte Docker, un kubeconfig) | `Sys.Modify` sur `/nodes/<node>` ou `/` | Équivaut à donner un accès root à l'hôte Docker. |

À documenter clairement : accorder `VM.*` sur `/nodes/<node>` n'a **aucun effet sur les VM** pour PVE [V]. `PVE::AccessControl::roles` (pve-access-control, `src/PVE/AccessControl.pm` l. 1905) parcourt le chemin de `/` jusqu'à la feuille : `/vms/100` hérite donc de `/` et de `/vms`, jamais de `/nodes`. Les rôles d'un pool sont recopiés sur `/vms/<vmid>` et `/storage/<id>` de ses membres (`PVE::RPCEnvironment`, l. 38-53). C'est donc un espace libre pour nos objets, mais un administrateur peut être surpris. `root@pam` et `Administrator` sur `/` ont tous les droits par propagation.

**Multi-nœuds.**

- **Hébergement de l'endpoint.** Un endpoint de type `guest: 105` est affiché sous le nœud qui exécute la VM 105 : le service le lit dans `/etc/pve/.vmlist` [V]. Il suit donc les migrations. Les actions partent du service de ce nœud.
- **Publication.** Chaque service publie ses objets « de niveau arbre » dans `kv/xguest-<plugin>`, au plus 32 Kio par clé [V], soit de l'ordre de 150 à 300 objets [S]. Il garde le détail localement.
- **Lecture.** Le chargeur interroge le service du nœud qui sert l'interface. Celui-ci assemble la liste du cluster par `get_node_kv`, sans appel réseau, et relaie les requêtes de détail ou d'action au nœud propriétaire, en transmettant le ticket.
- **Nœud éteint.** Ses objets restent affichés avec l'état `unknown` (gris), comme les VM d'un nœud hors ligne.

### 4.5 Le contrat d'interface

**Le principe : le plugin décrit, le chargeur dessine.** Le chargeur fait cinq choses, toutes en surcharges à l'exécution (Q7) :

1. Il lit `GET /api/v1/types` sur le service local : manifestes fusionnés, icônes et versions.
2. Pour chaque type, il ajoute `PVE.tree.ResourceTree.typeDefaults['xg-docker-container'] = {iconCls, text}` et une règle CSS pour l'icône SVG. Il enregistre aussi les descriptions de tâches (`override_task_descriptions`).
3. Il installe une fonction `transform` sur le lecteur de `PVE.data.ResourceStore`, qui ajoute les objets du dernier `GET /api/v1/resources` (interrogé toutes les 5 s et mis en cache). Le chargement de `/cluster/resources` n'est **jamais retardé** : en cas d'erreur, on ajoute la dernière liste connue ou rien.
4. Il surcharge `PVE.StdWorkspace.setContent` (panneau), `PVE.Utils.createCmdMenu` et `openTreeConsole` (menu et double-clic), et `ViewSelector.getViewFilter` (vues Pool et Tags).
5. Il définit `XG.panel.Config`, une sous-classe de `PVE.panel.Config` dont les `items` sont générés à partir des `tabs`.

**Correspondance entre types d'onglets et briques existantes** :

| `kind` | Rendu | Brique réutilisée [V] |
|---|---|---|
| `summary` | Cartes : état, champs clé-valeur, mini-graphiques, notes | `Proxmox.ObjectGrid`, `Proxmox.widget.RRDChart` |
| `config` | Lecture, et édition si `editable`, avec un formulaire généré depuis le schéma | `Proxmox.Utils.getFieldDefFromPropertySchema` (ajouté pour le stockage en 9.3, déjà utilisé par `ACMEPluginEdit`), `Proxmox.window.Edit` |
| `logs` | Journal paginé, avec suivi en direct | `Proxmox.panel.LogView` : URL avec `start` et `limit`, lignes `{n, t}`, comme les journaux de tâches |
| `console` | iframe vers la page console du service (xterm.js) | Les fichiers xterm.js de pve-xtermjs sont servis sous `/xtermjs/` ; on peut aussi embarquer xterm.js (licence MIT) |
| `charts` | Grille de graphiques | `Proxmox.data.RRDStore` (`rrdurl`, `timeframe`, `cf`) et `Proxmox.widget.RRDChart` |
| `table` | Sous-ressources : colonnes issues des `fields`, actions par ligne | `Ext.grid.Panel` |
| `tasks` | Tâches dont l'`id` correspond à l'objet | `Proxmox.node.Tasks`, filtré côté client |
| `json` | Vue en lecture seule | Une simple zone de texte |
| `iframe` | **Porte de sortie** : une page fournie par le plugin (`ui/...`), servie par le service, `sandbox="allow-scripts allow-forms"`, avec un petit pont `postMessage` (contexte : type, id, nœud, thème, langue ; demande de rafraîchissement) | — |

**Deux portes de sortie.**

1. **L'iframe**, disponible par défaut. Elle est indépendante du framework : elle survivra au passage à Yew.
2. **Du JS ExtJS « de confiance »** : un fichier `ui/extjs.js` qui définit un xtype. Il est désactivé par défaut et ne s'active que par l'administrateur, plugin par plugin, avec un avertissement : ce JS est lié aux versions de PVE, sans aucune garantie. Deux exemples de Q9 justifient cette prudence : les extensions de Lens, liées au code de l'hôte, sont mortes avec sa réécriture, et Grafana a renoncé en 13.3 à isoler le JS des plugins qui tourne dans sa page [W].

**Mode dégradé obligatoire.**

1. Chaque surcharge est dans un `try/catch`.
2. Au démarrage, le chargeur vérifie la version de l'interface : `Proxmox.UIVersion`, présent dans l'index depuis pve-manager 9.2.37 (30b149ee) [V], sinon `/nodes/{node}/version`. Il vérifie aussi la présence des classes et méthodes attendues.
3. Si quelque chose manque, il **ne surcharge rien**, affiche un message discret et propose un lien vers l'interface autonome du service.

C'est la leçon de Headlamp et de Cockpit (ignorer plutôt que casser), et le contraire des mods qui « have no sane failure mode ».

### 4.6 Deux exemples concrets

#### Docker

- **Où tourne Docker ?** De préférence **dans une VM**. La FAQ de PVE (n° 14) conseille une VM QEMU pour les conteneurs applicatifs et déconseille Docker directement sur l'hôte [W]. Le bug 4712 demande d'écrire dans la documentation que Docker dans un CT LXC ou sur l'hôte est fortement déconseillé [W]. Sur l'hôte, Docker modifie iptables, ce qui gêne le pare-feu PVE [S].
- **Le staff a déjà refusé cette fonction précise.** Sur le forum, un utilisateur demandait d'afficher les conteneurs Docker dans l'arbre, sous leur VM ou CT. Réponse de sterzy, de l'équipe Proxmox, le 12/11/2025 : « We do not support Docker containers on top of LXC containers » et « we probably won't add such a feature any time soon as it would just encourage a use case we want to avoid » [W] (<https://forum.proxmox.com/threads/docker-integration.175870/>). Une semaine plus tard, il renvoyait vers les modèles OCI de la 9.1. **Le type Docker restera donc un module tiers ; il ne servira pas de porte d'entrée upstream** (voir § 6).
- **Endpoint.** Il se déclare par `ssh://root@vm105`, ou par `tcp://vm105:2376` avec TLS, plus `guest: 105`. Il apparaît sous le nœud qui exécute la VM 105.
- **Arbre, v1 :**
  - `pve1` → VM et CT habituels ;
  - puis, groupés après eux, l'hôte « docker@vm105 » et ses stacks Compose ;
  - les conteneurs, seulement si `tree.show` est activé pour `container`.
- **Arbre, v2 :** imbrication (hôte → stack → conteneur). Elle demande de surcharger `groupChild` de l'arbre, un point d'accroche plus risqué.
- **Correspondance des opérations du provider** :

  | Opération | Appel Docker |
  |---|---|
  | `list` | `GET /containers/json?all=1` + label `com.docker.compose.project` |
  | `get` | `GET /containers/{id}/json` |
  | `metrics` | `GET /containers/{id}/stats?stream=false` |
  | `action start/stop/restart` | `POST /containers/{id}/start`, etc. |
  | `logs` | `GET /containers/{id}/logs?follow=1&timestamps=1` |
  | `console` | `POST /containers/{id}/exec`, puis attachement interactif |
  | `events` | `GET /events` |
  | stack `up`/`down` | `docker compose -p <projet> up -d` / `down` sur l'hôte (via SSH) |

#### Kubernetes

- **Endpoint.** Un cluster défini par un kubeconfig, rangé dans `/etc/pve/priv/xguest/k8s/<cluster>.yaml`, avec un *ServiceAccount* aux droits limités. Sa portée est `cluster`, donc il s'affiche sous « Datacenter ». Si les nœuds k8s sont des VM PVE, la correspondance nom ou `providerID` ↔ VMID permet d'afficher « nœud k8s = VM 201 » dans le résumé.
- **Types :**

  | Type | Où il apparaît | Onglets |
  |---|---|---|
  | `cluster` | Arbre | Résumé (version, nœuds, capacité CPU et mémoire, pods par état, graphiques de metrics-server), Namespaces, Charges de travail, Pods, Nœuds (avec `cordon` et `drain` en tâches), Événements |
  | `namespace` | Arbre en v2, table en v1 | — |
  | `workload` | Table | Actions `scale` (paramètre `replicas`) et `rollout restart` |
  | `pod` | Table | Journaux (conteneur au choix), console (`exec`), suppression |

- **Backend.** Le mode `serve` est **recommandé** : client-go avec des *informers*, ce qui évite de relancer `kubectl` toutes les 10 s.
- **Permissions plus fines.** Une option `namespacePools` peut faire correspondre namespaces et pools PVE, pour obtenir des ACL par namespace (`/pool/k8s-prod`). Le service vérifie les droits PVE, puis agit avec le *ServiceAccount* : **deux barrières**.

---

## 5. Types candidats

Les notes d'intérêt et de difficulté sont des **estimations** [S] : elles ne reposent sur aucune mesure. L'intérêt mesure le nombre de homelabs concernés et ce que le type apporte face aux outils existants. La difficulté se juge **avec le SDK en place** et en lecture seule d'abord ; les actions ajoutent un cran.

| Rang | Type | Intérêt | Difficulté | Comment le plugin parle à la cible | Place dans l'arbre | Remarques |
|---|---|---|---|---|---|---|
| 1 | **Docker** (conteneurs) et **stacks Compose**, dans une VM | ★★★ | Moyenne | API Docker Engine par SSH ou TCP+TLS ; `docker compose` par SSH pour `up`/`down` | Sous le nœud de la VM hôte | Le cas qui motive le projet. Refus upstream de cette fonction (§ 4.6) : il restera tiers. Trouver le `compose.yaml` d'une stack demande une convention (dossier connu ou labels `com.docker.compose.project.config_files`). |
| 2 | **IPMI, Redfish, Wake-on-LAN** (serveurs physiques et machines hors cluster) | ★★★ | Facile | `ipmitool` (console SOL par PTY, ce qui colle à l'opération `console`), API REST Redfish, paquet magique WoL | Datacenter → « Équipements » | Allumer le serveur de sauvegarde, lire les capteurs, garder une console sur un serveur planté. PVE gère déjà le WoL, mais **seulement pour les nœuds du cluster** (`POST /nodes/{node}/wakeonlan`, `PVE/API2/Nodes.pm` l. 758) [V]. |
| 3 | **Podman** | ★★ | Facile une fois Docker fait | API compatible Docker de `podman.socket`, ou API libpod | Comme Docker | Une variante d'endpoint du plugin Docker plutôt qu'un plugin à part [S]. |
| 4 | **Onduleur (NUT)** | ★★ | Facile | `upsc` et `upscmd` sur le serveur NUT | Sous le nœud qui lit l'onduleur | De beaux graphiques (charge, autonomie, tension) pour peu d'effort ; un bon **deuxième exemple** de SDK, très différent de Docker. |
| 5 | **Machines Linux par SSH** (Raspberry Pi, NAS, routeurs) | ★★ | Facile en lecture | `node_exporter` en HTTP pour les métriques ; SSH pour `reboot`, `shutdown` et la console | Datacenter → « Équipements » | Recoupe Prometheus et Grafana pour les métriques. Ce qui manque ailleurs, c'est la console et les actions dans la même interface. |
| 6 | **Kubernetes** (k3s, Talos, kubeadm) | ★★ | Difficile (moyenne en lecture seule) | client-go, mode `serve` avec *informers* | Datacenter → cluster k8s | Beaucoup de types d'objets, droits à mapper, volume de pods. Lien utile avec les VM qui portent les nœuds k8s. |
| 7 | **Équipements réseau** (OpenWrt, MikroTik, switchs SNMP) | ★★ | Moyenne | ubus/JSON-RPC, API REST RouterOS, SNMP | Datacenter → « Réseau » | Trafic par port, baux DHCP, redémarrage. Chaque marque a son API. |
| 8 | **Pools de runners GARM** | ★ (niche) | Moyenne | API REST de GARM : pools, runners, état | Datacenter → GARM | Synergie avec **ce dépôt** (provider GARM pour Proxmox) : chaque runner est déjà une VM PVE, que l'objet peut désigner comme `guest`. Montrerait que le SDK sert au-delà des conteneurs. |
| 9 | **Incus / LXD** sur une autre machine | ★ | Moyenne | API REST Incus sur TLS ; console et exec par websocket | Datacenter → hôte Incus | Pour ceux qui ont les deux. Incus sur l'hôte PVE lui-même serait en concurrence avec le LXC de PVE ; à éviter [S]. |
| 10 | **Instances cloud** (Hetzner Cloud, OVH, Scaleway, AWS EC2) | ★ | Moyenne | API REST des fournisseurs, jeton dans `/etc/pve/priv` | Datacenter → compte cloud | Homelabs hybrides. Les consoles varient (Hetzner : websocket VNC [S]) ; afficher le coût serait un plus. |
| 11 | **Bases de données** (PostgreSQL, MariaDB) | ★ | Moyenne | Connexion SQL avec un compte de supervision | Sous le CT ou la VM qui l'héberge | État, taille, connexions ; sauvegarde logique en tâche. Recoupe les outils dédiés. |
| 12 | **Nomad** | ★ | Moyenne | API HTTP : jobs, allocations, logs, exec | Datacenter → cluster Nomad | Peu répandu en homelab [S]. Bon test de généricité (jobs et allocations ≈ workloads et pods). |
| 13 | **systemd-nspawn** (machinectl) | ★ | Moyenne | `machinectl` et D-Bus | Sous le nœud | Tournerait **sur l'hôte PVE**, ce que le staff déconseille pour Docker pour les mêmes raisons ; peu de demande. |
| 14 | **Firecracker et autres microVM** | ★ | Difficile | Socket API de Firecracker, plus réseau et disques à gérer | Sous le nœud | Ce sont de vrais invités : ils voudraient des VMID, la migration, la sauvegarde, ce que B ne donne pas (Q3). pve-microvm a choisi les patchs (Q5). À laisser à upstream. |

**Ordre proposé pour le SDK.** On commence par Docker en lecture seule, le prototype (§ 7). Viennent ensuite **un onduleur NUT ou l'IPMI**, pour vérifier que le contrat n'est pas taillé pour Docker. Puis Kubernetes en lecture seule, qui pousse le contrat dans ses limites (volume, mode `serve`, objets imbriqués).

---

## 6. Risques, questions ouvertes et décisions

### 6.1 Risques

| # | Risque | Probabilité | Impact | Parade |
|---|---|---|---|---|
| R1 | Une mise à jour de pve-manager change l'un des points d'accroche : `setContent`, le lecteur du `ResourceStore`, `typeDefaults`, `createCmdMenu`, `getViewFilter`. | Moyenne sur un an [S]. Ces points existent sous la même forme en `stable-8` et en `master` [V]. | Nos objets disparaissent de l'arbre. L'interface d'origine reste intacte si le chargeur échoue fermé. | Vérification de version et de présence des classes au démarrage, `try/catch`, lien vers le mode autonome. Tests quotidiens contre pve-no-subscription et pvetest, comme le CI de PVE-mods [W]. |
| R2 | L'ancre de `index.html.tpl` change, ou un autre mod réécrit le fichier (c'est déjà le cas sur pve1). | Faible : la ligne `pvemanagerlib.js` est identique en 8 et en 9 [V]. | Le chargeur n'est plus inclus, sans casse. | Insertion entre marqueurs, échec fermé, notification PVE, prise en charge de pve-ui-overlays ; reverse proxy en option. |
| R3 | L'interface de bureau passe à Yew. | Certaine à long terme, sans date [W]. | Le chargeur ExtJS devient inutile. | Manifeste et contrat indépendants d'ExtJS, mode autonome, onglets iframe. Seul le moteur de rendu serait à refaire. |
| R4 | Faille dans le service : nouveau port réseau, CORS, CSRF, relais entre nœuds. | Moyenne si c'est fait à la main [S]. | Élevé : le service pilote Docker, ce qui équivaut à root sur l'hôte Docker. | Vérification de chaque requête par pveproxy (Q6), trois défenses CSRF, écoute limitée aux adresses du cluster, mode reverse proxy, relecture de sécurité avant toute mise en service sur pve1. |
| R5 | XSS par des données de plugin : nom de conteneur, label, ligne de journal. | Élevée si rien n'est fait (ces données viennent de l'extérieur). | Élevé : vol du ticket, car `PVEAuthCookie` n'est pas HttpOnly [V]. | Échappement systématique dans le moteur de rendu, icônes en SVG servies à part (jamais de HTML venu d'un plugin), iframes en `sandbox` sans `allow-same-origin`, CSP sur les pages du service. |
| R6 | L'utilitaire Perl dépend de modules internes (`PVE::RPCEnvironment`, `PVE::Cluster`). | Faible : ces fonctions sont celles de `qm` et `pct` [V]. | Plus de tâches natives. | Utilitaire minuscule et testé à chaque version ; si l'utilitaire casse, le service exécute l'action sans UPID et l'écrit dans son propre journal. |
| R7 | Lenteur de l'interface : un appel de plus toutes les 5 s, et des milliers d'objets dans l'arbre avec Kubernetes. | Moyenne [S]. | Arbre lent, navigateur chargé. | Seuls les objets « de niveau arbre » vont dans le store ; le reste passe par les onglets `table`. Cache côté service, et une limite par plugin. |
| R8 | Cluster : perte de quorum, services de versions différentes, limite de 32 Kio par clé. | Faible en mono-nœud ; réelle en cluster. | Objets figés ou partiels. | Format du canal clé-valeur versionné, lecture seule sans quorum signalée dans l'interface, détail gardé localement. |
| R9 | Le support de Proxmox, ou le forum, refuse d'aider sur un système qui porte un fichier modifié. | Possible : le staff « strongly prefer[s] vendors do not modify stock files » [W]. | Gêne lors d'un incident. | Désinstallation en une commande, mode sans patch, documentation du retour arrière. |
| R10 | Mauvaise compréhension des droits : `VM.*` sur `/nodes/<node>` ne touche pas les VM [V] mais touche nos objets. | Moyenne. | Droits plus larges que voulu. | Page d'aide, affichage des droits effectifs dans le panneau, préférence pour les pools. |
| R11 | Marque : « Proxmox » est une marque de Proxmox Server Solutions GmbH [S, non vérifié]. | — | Nom à changer après coup. | Ne pas mettre « Proxmox » dans le nom du projet. Écrire « pour Proxmox VE » dans la description. |
| R12 | Charge d'entretien : un SDK, des plugins et le suivi des versions de PVE pour un seul mainteneur. | Élevée [S]. | Le projet s'arrête et les utilisateurs restent sans mises à jour. | Petite surface (contrat stable, peu de points d'accroche), CI automatique, viser upstream à moyen terme. |

### 6.2 Questions ouvertes

La plupart se règlent avec le prototype. Les autres demandent une information de ta part.

1. **D'où vient la modification de `index.html.tpl` sur pve1 ?** Selon l'agent, ce n'est probablement pas PVE-mods (§ Q5). Tu peux le vérifier toi-même, en **lecture seule**, avec ces commandes (je ne les lance pas : tu as demandé que je ne touche pas à pve1) :

   ```bash
   grep -n "<script\|<link" /usr/share/pve-manager/index.html.tpl
   ```

   ```bash
   dpkg-divert --list | grep -i pve-manager
   ```

   ```bash
   grep -ls "pve-manager\|index.html.tpl" /etc/apt/apt.conf.d/* /var/lib/dpkg/info/*.triggers
   ```

   La réponse dit si le chargeur pourra cohabiter par simple insertion entre marqueurs, ou s'il faudra passer par pve-ui-overlays.
2. **L'utilitaire de tâches fonctionne-t-il hors de l'API ?** Il faut vérifier que `set_user` et `fork_worker` donnent bien une tâche au nom de l'utilisateur réel, visible et annulable dans l'interface [S]. → Prototype, jalon J3.
3. **Le navigateur envoie-t-il le cookie à un autre port, et le preflight CORS passe-t-il avec un certificat auto-signé ?** La norme dit oui pour le cookie [S] ; le certificat est le vrai doute. → Prototype, jalon J2.
4. **L'arbre accepte-t-il sans broncher des enregistrements de type inconnu sans `vmid` ?** Sont concernés le tri, le regroupement par nœud, les vues Pool et Tags, la recherche, le bouton « Plus » des menus. → Prototype, jalon J2.
5. **Les patchs de PVE-mods touchent-ils nos points d'accroche ?** D'après l'agent, ils modifient `PVE.node.StatusView` et `PVE.node.Summary` [W], pas l'arbre ni `setContent` [S]. → Test avec PVE-mods installé dans le PVE imbriqué.
6. **Le chargeur doit-il être sous AGPL ?** Je le suppose, parce qu'il surcharge des classes AGPL dans la même page (Q8). C'est sans gêne pour un projet libre, mais à confirmer si tu vises une autre licence pour l'ensemble.
7. **Le CLA de Proxmox** : je ne l'ai pas relu [S]. À lire avant toute proposition upstream.

### 6.3 Décisions à prendre

| # | Décision | Options | Ma recommandation |
|---|---|---|---|
| D1 | Lancer ou non le prototype | Oui / non / plus tard | **Oui**, limité au jalon J2 (Docker en lecture seule), puis bilan. |
| D2 | Où faire tourner le PVE imbriqué | Une VM sur pve1 (virtualisation imbriquée), une autre machine, ou un serveur loué | Une VM sur pve1 si tu l'acceptes : c'est **toi** qui la crées. Elle reste isolée et ne modifie pas l'hôte. Ce conteneur cloud n'a pas de `/dev/kvm` [V], je ne peux donc pas l'héberger ici. |
| D3 | Voie de chargement du JS | Ligne dans `index.html.tpl` avec trigger dpkg / reverse proxy / extension de navigateur | La **ligne avec trigger** dans le PVE imbriqué ; pour pve1, à choisir après le prototype (le reverse proxy si tu ne veux aucun fichier modifié). |
| D4 | Versions de PVE visées | 9.2 et plus / 9.x et 8.4 | **9.2 et plus.** PVE 8 est en fin de vie depuis août 2026 [W]. Les points d'accroche existent pourtant aussi en `stable-8` [V] : la 8.4 marcherait sans doute, mais sans tests. |
| D5 | Cluster dès la v1 ? | Mono-nœud / cluster | **Conçu pour le cluster, testé d'abord en mono-nœud** ; cluster imbriqué de 3 nœuds au jalon J5. |
| D6 | Langage du service | Go / Rust / Perl / Python | **Go** (même outillage que ce dépôt, clients Docker et k8s officiels). Rust serait plus proche de PDM et de Yew, mais l'avantage reste théorique tant qu'il n'y a pas d'API upstream. |
| D7 | Où vit le code | Ce dépôt (`garm-provider-proxmox`) / un nouveau dépôt | **Un nouveau dépôt** : ce dépôt est un provider GARM, sans rapport direct. |
| D8 | Nom du projet | — | Un nom neutre, sans « Proxmox ». |
| D9 | Où tourne ton Docker aujourd'hui | VM / CT LXC / hôte pve1 | Tu me le dis ; le prototype s'y adapte. Une VM est le cas recommandé et le plus simple. |
| D10 | Proposition upstream | Jamais / après le prototype / tout de suite | **Après le prototype**, avec une démonstration générique (IPMI ou NUT), pas Docker. |

---

## 7. Plan par jalons

Le verdict est positif, avec des limites. Voici donc un plan qui avance **par petites étapes réversibles**. Chaque jalon se termine par un bilan et ton accord avant le suivant. **Rien ne se fait sur pve1** : tout se passe dans un PVE imbriqué, et seulement après ton accord. Les durées sont des estimations [S] pour une personne, à temps partiel.

| Jalon | Objectif | Contenu | Critères de sortie | Questions et risques traités |
|---|---|---|---|---|
| **J0. Décisions** | Valider ce document. | Tes réponses aux décisions D1 à D10 (§ 6.3). | Go ou no-go pour J1-J2. | — |
| **J1. Banc de test** (½ journée) | Disposer d'un PVE jetable. | **Une VM PVE 9.3 que tu crées toi-même**, sur pve1 ou ailleurs (D2) : 2 à 4 vCPU de type `host`, 6 à 8 Gio de RAM, 64 Go de disque, réseau isolé ou NAT. Instantané « propre » juste après l'installation. Dedans, une VM Debian avec Docker (virtualisation imbriquée) ou, à défaut, Docker installé directement sur ce PVE jetable. Optionnel : un deuxième instantané en 9.2 pour tester les deux versions. | Interface web joignable ; on revient à « propre » en une commande. | Isolation de pve1. |
| **J2. Prototype Docker en lecture seule** (2 à 3 semaines) | Prouver l'idée de bout en bout, sans aucune action. | Service Go minimal : authentification par `/access/permissions`, un endpoint Docker, `list`, `get`, `logs` sans suivi, CPU et mémoire instantanés. Plugin Docker en exécutable. Chargeur JS avec les cinq points d'accroche. Onglets `summary`, `logs` et `json`. Installation par un script, ligne ajoutée entre marqueurs. | Conteneurs et stacks visibles sous le nœud, avec leur panneau. Un utilisateur `PVEAuditor` les voit, un utilisateur sans droits ne les voit pas. Si l'on casse exprès un point d'accroche, le chargeur se désactive et l'interface d'origine reste intacte. Après désinstallation, `dpkg --verify pve-manager` est propre. | Questions ouvertes 3 et 4 ; R1, R2, R5. |
| **J3. Actions, tâches, droits** (1 à 2 semaines) | Agir sans court-circuiter PVE. | `start`, `stop`, `restart` en tâches UPID par l'utilitaire Perl ; vérification CSRF et `Origin` ; tags et pools. | Les tâches apparaissent dans le journal, au nom de l'utilisateur. Un `PVEVMUser` sur un pool agit sur les objets de ce pool et pas sur les autres. | Question 2 ; R4, R6, R10. |
| **J4. Console, journaux en direct, graphiques** (1 à 2 semaines) | Couvrir les onglets « vivants ». | Pont PTY ↔ websocket pour `exec`, `logs --follow`, RRD propres au service et graphiques natifs. | Console utilisable ; graphiques sur une heure et sur un jour ; pas de fuite de processus après fermeture d'onglet. | R7. |
| **J5. Cluster** (1 à 2 semaines) | Valider le multi-nœuds. | Trois PVE imbriqués en cluster. Canal clé-valeur, relais des actions, nœud éteint, perte de quorum, migration de la VM Docker. | Les objets suivent la VM migrée ; état `unknown` sur un nœud éteint ; lecture seule signalée sans quorum. | R8 ; D5. |
| **J6. Paquet et SDK** (3 à 4 semaines) | Rendre la chose installable et réutilisable. | `.deb` avec trigger dpkg et unité `.path`, prise en charge de pve-ui-overlays, tests de mise à jour (9.2 → 9.3 et une mise à jour pvetest), cohabitation avec PVE-mods, documentation du manifeste et du contrat, un deuxième plugin (NUT ou IPMI), Kubernetes en lecture seule. | Une mise à jour de pve-manager réapplique la ligne sans intervention ; le deuxième plugin n'a demandé aucun changement du contrat. | Question 5 ; R1, R2, R3, R12. |
| **J7. Bilan et suite** | Décider pour pve1 et pour upstream. | Relecture de sécurité ; choix de la voie de chargement sur pve1 (D3) ; brouillon de RFC pour pve-devel, calqué sur `/plugins/storage` (D10). | Ta décision : installer sur pve1, proposer upstream, ou s'arrêter là. | Question 7 ; R9, R11. |

**Total jusqu'à J6 : environ 2 à 3 mois** [S], ce qui rejoint l'estimation du verdict.

**Ce que je te demanderai avant J1** (via AskUserQuestion, comme convenu) : où créer la VM, quelle version de PVE y installer et comment y accéder. Je n'utiliserai **aucun** accès à pve1.

---

## Annexe A. Commandes d'exploration

Toutes ont été lancées dans `…/scratchpad/src/`, sur les clones de `git.proxmox.com`. Elles ne font que lire.

**Clonage** (une fois par dépôt, puis `git fetch` des branches `stable-8` ou `stable-bookworm`) :

```bash
for r in pve-manager proxmox-widget-toolkit qemu-server pve-container pve-guest-common pve-cluster pve-access-control pve-ha-manager pve-firewall pve-storage pve-common pve-http-server; do git clone -q https://git.proxmox.com/git/$r.git; done
```

État au 19/12/2026 (`master`, date de commit) : pve-manager `ca3bcb0f` (9.3.1, 17/12), proxmox-widget-toolkit `b78504d`, pve-access-control `7dfa5c9`, pve-cluster `c193036`, pve-common `228bf0a`, pve-container `045dd6d`, pve-firewall `2afc316`, pve-guest-common `17c2695`, pve-ha-manager `c86bca4`, pve-http-server `c6685e4`, pve-storage `3ac027f`, qemu-server `f3896e47`.

**Q1 et Q3 : la vmlist et les types codés en dur**

```bash
grep -rn "qemu-server\|\"lxc\"\|lxc/" pve-cluster/src/pmxcfs/*.c pve-cluster/src/pmxcfs/*.h
```

```bash
grep -n "VMTYPE\|vmlist_hash_insert_vm\|dir_contain_vm_config\|memdb_recreate_vmlist" pve-cluster/src/pmxcfs/*.c pve-cluster/src/pmxcfs/*.h
```

```bash
grep -n "pve2-\|pve9-\|rrd/\|kvstore" pve-cluster/src/pmxcfs/status.c
```

```bash
sed -n 20,120p pve-cluster/src/PVE/Cluster.pm | grep -n "observed\|=> 1"
```

```bash
grep -n "path => 'resources'" -A 140 pve-manager/PVE/API2/Cluster.pm
```

```bash
grep -rn "'qemu'\|'lxc'" pve-manager/www/manager6 | awk -F: '{print $1}' | sort | uniq -c | sort -rn
```

**Q2 : les points d'extension**

```bash
grep -n "Custom\|APIVER\|APIAGE" pve-storage/src/PVE/Storage.pm
```

```bash
grep -n "sub exec_hookscript" -A 15 pve-guest-common/src/PVE/GuestHelpers.pm
```

```bash
grep -n "register\|PVEVM\|PVECT" pve-ha-manager/src/PVE/HA/Env/PVE2.pm
```

**Q3 et Q6 : droits, authentification, tâches**

```bash
grep -n "sub check_path\|sub verify_privname\|my \$privgroups\|sub verify_ticket\|sub roles" pve-access-control/src/PVE/AccessControl.pm
```

```bash
sed -n "$(grep -n 'sub auth_handler' pve-manager/PVE/HTTPServer.pm | cut -d: -f1),+75p" pve-manager/PVE/HTTPServer.pm
```

```bash
grep -n "^sub \|tasks/active\|tasks/index" pve-common/src/PVE/RESTEnvironment.pm
```

```bash
grep -n "^sub register_method" -A 60 pve-common/src/PVE/RESTHandler.pm
```

**Q4 : l'histoire des types sdn, network, pool et OCI**

```bash
git -C pve-manager log --format='%h %ad %an | %s' --date=short -S"sdn: {" -- www/manager6/tree/ResourceTree.js
```

```bash
git -C pve-manager show --stat a36565ba afc237df 9233148b
```

```bash
grep -rn "PVE::RS::\|skopeo" pve-container/src/PVE/LXC/Create.pm pve-storage/src/PVE/API2/Storage/
```

**Q5 et Q7 : interface, gabarit, stabilité des points d'accroche**

```bash
cat pve-manager/www/index.html.tpl
```

```bash
git -C pve-manager diff origin/stable-8 origin/master -- www/index.html.tpl
```

```bash
for b in origin/stable-8 origin/master; do git -C pve-manager show $b:www/manager6/Workspace.js | grep -n "setContent\|treeTypeToClass"; done
```

```bash
git -C pve-manager show --stat 8d1d8fc5 | tail -1
```

```bash
grep -n "override_task_descriptions\|getFieldDefFromPropertySchema\|setAuthData" proxmox-widget-toolkit/src/Utils.js
```

**Q8 : licences**

```bash
for r in pve-manager proxmox-widget-toolkit pve-storage pve-common pve-cluster pve-access-control; do grep -m3 -i "license\|AGPL\|GNU" $r/debian/copyright; done
```

**Contrat GARM** (dépôt de travail et module Go) :

```bash
grep -rn "GARM_" "$(go env GOMODCACHE)/github.com/cloudbase/garm-provider-common@v0.1.11/execution/"
```

---

## Annexe B. Sources web

Lues le 19/12/2026, en général par des agents de recherche [W].

**Annonces et feuilles de route**

- Feuille de route de PVE : <https://pve.proxmox.com/wiki/Roadmap>
- Annonce de PVE 9.3 : <https://forum.proxmox.com/threads/proxmox-virtual-environment-9-3-released.187799/>
- Feuille de route de PDM : <https://pdm.proxmox.com/docs/roadmap.html>
- Mise à niveau de 8 vers 9 : <https://pve.proxmox.com/wiki/Upgrade_from_8_to_9>
- FAQ de PVE : <https://pve.proxmox.com/pve-docs/chapter-pve-faq.html>
- Chapitre conteneurs (pct) : <https://pve.proxmox.com/pve-docs/chapter-pct.html>

**Positions du staff (listes et forum)**

- Lamprecht, 2022, sur les « JS includes » : <https://lists.proxmox.com/pipermail/pve-devel/2022-November/054466.html> et <https://lore.proxmox.com/all/Y3s2LbBQoTTNwVfn>
- Csapak, 2026, « no hook » : <https://lore.proxmox.com/all/602291cb-edfa-4dc3-8e6c-33224de64318@proxmox.com/T/>
- Fil pve-devel lié aux plugins d'interface : <https://lore.proxmox.com/all/026ab4f3-d6ed-4a7f-8043-34b8a7a1b589@proxmox.com/T>, <https://lore.proxmox.com/pve-devel/eec17f6f-3521-4368-9457-3ce89f6b7c3d>
- pve-devel 2025 : <https://lists.proxmox.com/pipermail/pve-devel/2025-June/071356.html>, <https://lists.proxmox.com/pipermail/pve-devel/2025-July/073840.html>, <https://lists.proxmox.com/pipermail/pve-devel/2025-December/077733.html>, <https://lists.proxmox.com/pipermail/pve-devel/2025-December/077734.html>
- Séries de patchs (stockage par schéma, réseau, OCI) : <https://lore.proxmox.com/pve-devel/20251121165858.818307-1-m.carrara>, <https://lore.proxmox.com/pve-devel/20260623143402.772452-1-m.carrara>, <https://lore.proxmox.com/20261113203330.932813-17-m.carrara>, <https://lore.proxmox.com/20251113161926.793020-18-s.hanreich>, <https://lore.proxmox.com/20251008171028.196998-7-f.schauer>
- Forum, extension de l'interface : <https://forum.proxmox.com/threads/supported-way-to-extend-the-pve-web-ui-for-a-third-party-package.185017/>, <https://forum.proxmox.com/threads/plugin-api-or-how-to-add-features-to-proxmox-web-gui.7231/>, <https://forum.proxmox.com/threads/plugin-manager-for-proxmox.174296>, <https://forum.proxmox.com/threads/is-there-a-mod-repository-how-to-make-mods.159457/>
- Forum, Docker : <https://forum.proxmox.com/threads/docker-integration.175870/>, <https://forum.proxmox.com/threads/docker-support-directly-using-proxmox-ve-webif.168193/>
- Forum, pannes après mise à jour : <https://forum.proxmox.com/threads/blank-webui-after-update-to-8-4-5.168712/>, <https://forum.proxmox.com/threads/no-web-gui-after-upgrade-from-9-0-11-to-9-1-6.181319/>
- Forum, pve-ui-overlays : <https://forum.proxmox.com/threads/pve-ui-overlays-let-several-pve-web-ui-add-ons-coexist-without-fighting-over-index-html-tpl.187518/>

**Projets tiers qui modifient PVE**

- PVE-mods : <https://github.com/Meliox/PVE-mods>, issues « patch-break » : <https://github.com/Meliox/PVE-mods/issues?q=is%3Aissue+label%3Apatch-break>, rapport de compatibilité : <https://github.com/Meliox/PVE-mods/blob/compatibility-data/report.md>
- pve-microvm : <https://github.com/rcarmo/pve-microvm> (issues 7, 19, 20)
- ProxMorph : <https://github.com/IT-BAER/proxmorph> (issues 45, 47)
- pve-ui-overlays : <https://github.com/rdmitry0911/pve-ui-overlays>
- community-scripts, post-install : <https://github.com/community-scripts/ProxmoxVE/commits/main/tools/pve/post-pve-install.sh>
- pve-nag-buster : <https://github.com/foundObjects/pve-nag-buster> ; PVEDiscordDark : <https://github.com/Weilbyte/PVEDiscordDark>

**Autres écosystèmes (Q9)**

- oVirt, plugins d'interface : <https://ovirt.org/develop/release-management/features/ux/uiplugins43.html>
- Cockpit, paquets : <https://docs.cockpit-project.org/cockpit-guide/latest/guide/packages.html>
- OpenStack Horizon, panneaux enfichables : <https://docs.openstack.org/horizon/latest/configuration/pluggable_panels.html>
- GARM : <https://github.com/cloudbase/garm>
- Dépôts clonés depuis GitHub et lus par les agents : `cockpit-project/cockpit`, `cockpit-project/cockpit-podman`, `cockpit-project/cockpit-machines`, `kubernetes-sigs/headlamp`, `grafana/grafana-plugin-sdk-go`, `cloudbase/garm`, `cloudbase/garm-provider-common`, `hashicorp/go-plugin`. Deux PDF de documentation vSphere ont aussi été lus.
