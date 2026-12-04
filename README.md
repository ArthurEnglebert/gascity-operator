# gascity-operator

Un opérateur Kubernetes pour [Gas City](https://github.com/gastownhall/gascity). Deux objets du cluster : un **Dolt géré** (`DoltCluster`, une base et un compte par ville) et la **ville** (`City`), qui a **son propre superviseur** (un StatefulSet d'une réplique, un volume, un bail) et **plusieurs maires** : celui de la ville, des maires par sujet, un maire par rig. L'opérateur découvre les maires par l'API de `gc` (la ville reste un dossier), prépare un volume par maire, et peut en allumer ou éteindre chacun ; chaque maire tourne dans un pod à part, créé par `gc`. Un contrôleur prend à sa charge ce qui se fait aujourd'hui à la main : base et comptes, démarrage du superviseur, sondes de santé, volumes, reprise seule après la perte d'un nœud (derrière un bail, NFS accepté), nettoyage des pods d'agents, mises à jour.

État : **conception proposée, révision 3** (aucun code). Le document est [`docs/design.md`](docs/design.md), en anglais : il est destiné à être proposé en amont avant d'être figé ; rien ici n'est stable. L'étape 1 dépend de changements de `gc` (compte Dolt non `root`, volume persistant par session nommée, sonde de reprise), listés au §15. Deux limites à connaître : une seule `City` par espace de noms tant que `gc` n'étiquette pas ses pods par ville, et « le maire s'endort seul et se réveille au besoin » n'est pas possible aujourd'hui pour un maire en pod (§9.4).

## Règles

- Aucun secret, aucune adresse, aucun nom de machine dans le dépôt : il a vocation à être proposé en amont.
- Flux : ticket, branche, MR, fusion. `main` est protégée.
