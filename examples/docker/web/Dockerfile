FROM node:22-alpine
WORKDIR /app
COPY package.json ./
RUN npm install --no-audit --no-fund && chown node:node /app
COPY --chown=node:node . .
USER node
CMD ["npx", "vite", "--host", "0.0.0.0"]
