import { message } from "./message.js";

const show = (text) => {
  document.getElementById("message").textContent = text;
};
show(message);
document.getElementById("address").textContent = import.meta.env.VITE_PUBLIC_URL;

const button = document.getElementById("count");
button.onclick = () => {
  button.textContent = Number(button.textContent) + 1;
};

// Editing message.js updates the heading without reloading the page.
import.meta.hot?.accept("./message.js", (next) => show(next.message));
